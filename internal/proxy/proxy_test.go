package proxy_test

import (
	"bufio"
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/amryadam/agy-pool/internal/oauth"
	"github.com/amryadam/agy-pool/internal/proxy"
	"github.com/amryadam/agy-pool/internal/quota"
	"github.com/amryadam/agy-pool/internal/router"
	"github.com/amryadam/agy-pool/internal/store"
)

type testFixture struct {
	store  *store.Store
	router *router.Router
	tokens *oauth.TokenManager
	quota  *quota.Client
	server *proxy.Server
}

func newTestFixture(
	t *testing.T,
	accounts []store.AccountConfig,
	tokens map[string]store.Token,
	cloudCodeURL string,
	aiCodeURL string,
	tokenEndpoint string,
	quotaURL string,
) *testFixture {
	t.Helper()

	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	cfg := st.Config()
	cfg.OAuth = store.OAuthConfig{
		ClientID:     "test-client-id.apps.googleusercontent.com",
		ClientSecret: "test-client-secret",
	}
	cfg.Accounts = accounts
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	for alias, tok := range tokens {
		if err := st.SaveToken(alias, tok); err != nil {
			t.Fatalf("SaveToken(%q): %v", alias, err)
		}
	}

	rt := router.New(accounts, nil)
	tm := oauth.NewManager(st, tokenEndpoint, nil)
	if quotaURL == "" {
		quotaURL = cloudCodeURL
	}
	qc := quota.NewClient(quotaURL, nil)

	srv, err := proxy.New(proxy.Config{
		CloudCodeUpstream: cloudCodeURL,
		AICodeUpstream:    aiCodeURL,
		Router:            rt,
		Tokens:            tm,
		Quota:             qc,
	})
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}

	return &testFixture{
		store:  st,
		router: rt,
		tokens: tm,
		quota:  qc,
		server: srv,
	}
}

func validToken(access, refresh string) store.Token {
	return store.Token{
		AccessToken:  access,
		TokenType:    "Bearer",
		RefreshToken: refresh,
		Expiry:       time.Now().Add(time.Hour),
	}
}

func TestProxyStreamsSSEAndSwapsAuthorization(t *testing.T) {
	const (
		wantUA    = "agy/2.0.1 (darwin; arm64)"
		rawReqStr = `{"model":"gemini-2.5-pro","request":{"systemInstruction":{"parts":[{"text":"keep-exact-bytes"}]},"labels":{"cascade_id":"orig-cascade-1"}}}`
	)

	var (
		gotAuth string
		gotUA   string
		gotBody string
	)
	chunk2Release := make(chan struct{})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		gotUA = r.Header.Get("User-Agent")
		b, _ := io.ReadAll(r.Body)
		gotBody = string(b)

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)

		_, _ = fmt.Fprint(w, "data: {\"chunk\":1}\n\n")
		flusher.Flush()

		<-chunk2Release
		_, _ = fmt.Fprint(w, "data: {\"chunk\":2}\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	fx := newTestFixture(
		t,
		[]store.AccountConfig{{Alias: "acct-a", Email: "a@example.com", Enabled: true}},
		map[string]store.Token{"acct-a": validToken("pool-token-a", "ref-a")},
		upstream.URL,
		upstream.URL,
		"",
		upstream.URL,
	)

	proxySrv := httptest.NewServer(fx.server.CloudCodeHandler())
	defer proxySrv.Close()

	req, err := http.NewRequest(http.MethodPost, proxySrv.URL+"/v1internal:streamGenerateContent?alt=sse", strings.NewReader(rawReqStr))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Authorization", "Bearer agy-local-dummy-token")
	req.Header.Set("User-Agent", wantUA)
	req.Header.Set("Content-Type", "application/json")

	resp, err := proxySrv.Client().Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}

	// Verify first chunk arrives before chunk 2 is released (streaming flush).
	br := bufio.NewReader(resp.Body)
	line1, err := br.ReadString('\n')
	if err != nil {
		t.Fatalf("read chunk 1: %v", err)
	}
	if strings.TrimSpace(line1) != `data: {"chunk":1}` {
		t.Fatalf("line1 = %q, want data: {\"chunk\":1}", line1)
	}

	close(chunk2Release)
	rest, err := io.ReadAll(br)
	if err != nil {
		t.Fatalf("read remaining stream: %v", err)
	}
	if !strings.Contains(string(rest), `data: {"chunk":2}`) {
		t.Fatalf("remaining stream = %q, want chunk 2", string(rest))
	}

	if gotAuth != "Bearer pool-token-a" {
		t.Errorf("upstream Authorization = %q, want Bearer pool-token-a", gotAuth)
	}
	if gotUA != wantUA {
		t.Errorf("upstream User-Agent = %q, want %q", gotUA, wantUA)
	}
	if gotBody != rawReqStr {
		t.Errorf("upstream raw body was modified:\ngot:  %s\nwant: %s", gotBody, rawReqStr)
	}
}

func TestProxyFailoverOn429RemapsIDsTransparently(t *testing.T) {
	const (
		origCascade = "11111111-1111-4111-8111-111111111111"
		origTraj    = "22222222-2222-4222-8222-222222222222"
		origSession = "33333333-3333-4333-8333-333333333333"
		rawSysInstr = `{"parts":[{"text":"exact  spacing  preserved"}]}`
	)

	var (
		mu             sync.Mutex
		upstreamBodies []map[string]json.RawMessage
		upstreamTraj   []string
		upstreamAuths  []string
		quotaCalls     int
	)

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1internal:retrieveUserQuotaSummary" {
			mu.Lock()
			quotaCalls++
			mu.Unlock()
			w.Header().Set("Content-Type", "application/json")
			reset := time.Now().Add(30 * time.Minute).UTC().Format(time.RFC3339)
			_, _ = fmt.Fprintf(w, `{"groups":[{"buckets":[{"bucketId":"3p-5h","remainingFraction":0.0,"resetTime":%q}]}]}`, reset)
			return
		}

		body, _ := io.ReadAll(r.Body)
		var parsed map[string]json.RawMessage
		_ = json.Unmarshal(body, &parsed)

		mu.Lock()
		upstreamAuths = append(upstreamAuths, r.Header.Get("Authorization"))
		upstreamTraj = append(upstreamTraj, r.Header.Get("X-Aicode-Trajectory-Id"))
		upstreamBodies = append(upstreamBodies, parsed)
		mu.Unlock()

		if r.Header.Get("Authorization") == "Bearer tok-a" {
			http.Error(w, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`, http.StatusTooManyRequests)
			return
		}

		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		_, _ = fmt.Fprint(w, "data: {\"ok\":true}\n\n")
	}))
	defer upstream.Close()

	fx := newTestFixture(
		t,
		[]store.AccountConfig{
			{Alias: "acct-a", Email: "a@example.com", Enabled: true},
			{Alias: "acct-b", Email: "b@example.com", Enabled: true},
		},
		map[string]store.Token{
			"acct-a": validToken("tok-a", "ref-a"),
			"acct-b": validToken("tok-b", "ref-b"),
		},
		upstream.URL,
		upstream.URL,
		"",
		upstream.URL,
	)

	proxySrv := httptest.NewServer(fx.server.CloudCodeHandler())
	defer proxySrv.Close()

	reqBody := fmt.Sprintf(
		`{"model":"claude-sonnet-4","request":{"systemInstruction":%s,"labels":{"cascade_id":%q,"trajectory_id":%q,"sessionId":%q,"extra":"keep"}}}`,
		rawSysInstr, origCascade, origTraj, origSession,
	)

	req, err := http.NewRequest(http.MethodPost, proxySrv.URL+"/v1internal:streamGenerateContent?alt=sse", strings.NewReader(reqBody))
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("X-Aicode-Trajectory-Id", origTraj)

	resp, err := proxySrv.Client().Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200; body=%s", resp.StatusCode, string(body))
	}
	if !strings.Contains(string(body), `data: {"ok":true}`) {
		t.Fatalf("body = %q, want SSE data", string(body))
	}

	mu.Lock()
	defer mu.Unlock()
	if quotaCalls != 1 {
		t.Errorf("quotaCalls = %d, want 1", quotaCalls)
	}
	if len(upstreamAuths) != 2 {
		t.Fatalf("expected 2 upstream attempts, got %d", len(upstreamAuths))
	}
	if upstreamAuths[0] != "Bearer tok-a" || upstreamAuths[1] != "Bearer tok-b" {
		t.Fatalf("upstream auth sequence = %v, want [Bearer tok-a, Bearer tok-b]", upstreamAuths)
	}

	var reqObj map[string]json.RawMessage
	if err := json.Unmarshal(upstreamBodies[1]["request"], &reqObj); err != nil {
		t.Fatalf("unmarshal retry request: %v", err)
	}
	if string(reqObj["systemInstruction"]) != rawSysInstr {
		t.Errorf("systemInstruction altered: got %s, want %s", string(reqObj["systemInstruction"]), rawSysInstr)
	}

	var labels map[string]string
	if err := json.Unmarshal(reqObj["labels"], &labels); err != nil {
		t.Fatalf("unmarshal retry labels: %v", err)
	}
	if labels["cascade_id"] == "" || labels["cascade_id"] == origCascade {
		t.Errorf("cascade_id not remapped: got %q", labels["cascade_id"])
	}
	if labels["trajectory_id"] == "" || labels["trajectory_id"] == origTraj {
		t.Errorf("trajectory_id not remapped: got %q", labels["trajectory_id"])
	}
	if labels["sessionId"] == "" || labels["sessionId"] == origSession {
		t.Errorf("sessionId not remapped: got %q", labels["sessionId"])
	}
	if labels["extra"] != "keep" {
		t.Errorf("extra label lost: got %q, want keep", labels["extra"])
	}
	if upstreamTraj[1] != labels["trajectory_id"] {
		t.Errorf("X-Aicode-Trajectory-Id header = %q, want %q", upstreamTraj[1], labels["trajectory_id"])
	}
}

func TestProxyFailoverOn200EmbeddedResourceExhausted(t *testing.T) {
	var attempts atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1internal:retrieveUserQuotaSummary" {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"groups":[]}`))
			return
		}

		n := attempts.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		if n == 1 {
			_, _ = fmt.Fprint(w, ": keep-alive\n\n")
			_, _ = fmt.Fprint(w, "data: {\"error\":{\"code\":429,\"status\":\"RESOURCE_EXHAUSTED\"}}\n\n")
			return
		}
		_, _ = fmt.Fprint(w, "data: {\"candidates\":[{\"content\":\"clean\"}]}\n\n")
	}))
	defer upstream.Close()

	fx := newTestFixture(
		t,
		[]store.AccountConfig{
			{Alias: "acct-a", Email: "a@example.com", Enabled: true},
			{Alias: "acct-b", Email: "b@example.com", Enabled: true},
		},
		map[string]store.Token{
			"acct-a": validToken("tok-a", "ref-a"),
			"acct-b": validToken("tok-b", "ref-b"),
		},
		upstream.URL,
		upstream.URL,
		"",
		upstream.URL,
	)

	proxySrv := httptest.NewServer(fx.server.CloudCodeHandler())
	defer proxySrv.Close()

	req, _ := http.NewRequest(http.MethodPost, proxySrv.URL+"/v1internal:streamGenerateContent?alt=sse",
		strings.NewReader(`{"model":"gemini-2.5-pro","request":{"labels":{"cascade_id":"c-embed-1"}}}`))
	req.Header.Set("Content-Type", "application/json")

	resp, err := proxySrv.Client().Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if attempts.Load() != 2 {
		t.Fatalf("attempts = %d, want 2", attempts.Load())
	}
	if strings.Contains(string(body), "RESOURCE_EXHAUSTED") {
		t.Fatalf("client saw leaked RESOURCE_EXHAUSTED frame: %s", string(body))
	}
	if !strings.Contains(string(body), `"content":"clean"`) {
		t.Fatalf("client body = %s, want clean response", string(body))
	}
}

func TestProxyDoesNotRetryAfterFirstHealthySSEFrame(t *testing.T) {
	var attempts atomic.Int32

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Type", "text/event-stream")
		w.WriteHeader(http.StatusOK)
		flusher := w.(http.Flusher)
		_, _ = fmt.Fprint(w, "data: {\"chunk\":1}\n\n")
		flusher.Flush()
		_, _ = fmt.Fprint(w, "data: {\"error\":{\"status\":\"RESOURCE_EXHAUSTED\"}}\n\n")
		flusher.Flush()
	}))
	defer upstream.Close()

	fx := newTestFixture(
		t,
		[]store.AccountConfig{
			{Alias: "acct-a", Email: "a@example.com", Enabled: true},
			{Alias: "acct-b", Email: "b@example.com", Enabled: true},
		},
		map[string]store.Token{
			"acct-a": validToken("tok-a", "ref-a"),
			"acct-b": validToken("tok-b", "ref-b"),
		},
		upstream.URL,
		upstream.URL,
		"",
		upstream.URL,
	)

	proxySrv := httptest.NewServer(fx.server.CloudCodeHandler())
	defer proxySrv.Close()

	req, _ := http.NewRequest(http.MethodPost, proxySrv.URL+"/v1internal:streamGenerateContent?alt=sse",
		strings.NewReader(`{"model":"gemini-2.5-pro","request":{"labels":{"cascade_id":"c-mid-1"}}}`))
	req.Header.Set("Content-Type", "application/json")

	resp, err := proxySrv.Client().Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if attempts.Load() != 1 {
		t.Fatalf("attempts = %d, want 1 (must not retry after first healthy frame)", attempts.Load())
	}
	if !strings.Contains(string(body), `"chunk":1`) || !strings.Contains(string(body), "RESOURCE_EXHAUSTED") {
		t.Fatalf("expected both frames streamed through, got: %s", string(body))
	}
}

func TestProxy401TriggersSingleForceRefreshRetry(t *testing.T) {
	t.Run("refresh succeeds on retry", func(t *testing.T) {
		var refreshCalls atomic.Int32
		oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			refreshCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"fresh-token-a","token_type":"Bearer","expires_in":3600}`))
		}))
		defer oauthSrv.Close()

		var auths []string
		var mu sync.Mutex
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			auth := r.Header.Get("Authorization")
			mu.Lock()
			auths = append(auths, auth)
			mu.Unlock()

			if auth == "Bearer stale-token-a" {
				http.Error(w, "unauthorized", http.StatusUnauthorized)
				return
			}
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte(`{"ok":true}`))
		}))
		defer upstream.Close()

		fx := newTestFixture(
			t,
			[]store.AccountConfig{{Alias: "acct-a", Email: "a@example.com", Enabled: true}},
			map[string]store.Token{"acct-a": validToken("stale-token-a", "ref-a")},
			upstream.URL,
			upstream.URL,
			oauthSrv.URL,
			upstream.URL,
		)

		proxySrv := httptest.NewServer(fx.server.CloudCodeHandler())
		defer proxySrv.Close()

		req, _ := http.NewRequest(http.MethodPost, proxySrv.URL+"/v1internal:loadCodeAssist", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")

		resp, err := proxySrv.Client().Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		resp.Body.Close()

		if resp.StatusCode != http.StatusOK {
			t.Fatalf("status = %d, want 200", resp.StatusCode)
		}
		if refreshCalls.Load() != 1 {
			t.Fatalf("refreshCalls = %d, want 1", refreshCalls.Load())
		}
		mu.Lock()
		defer mu.Unlock()
		if len(auths) != 2 || auths[0] != "Bearer stale-token-a" || auths[1] != "Bearer fresh-token-a" {
			t.Fatalf("auth sequence = %v, want [Bearer stale-token-a, Bearer fresh-token-a]", auths)
		}
	})

	t.Run("persistent 401 marks auth error on router", func(t *testing.T) {
		var refreshCalls atomic.Int32
		oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			refreshCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"access_token":"still-rejected-token","token_type":"Bearer","expires_in":3600}`))
		}))
		defer oauthSrv.Close()

		var upstreamCalls atomic.Int32
		upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			upstreamCalls.Add(1)
			http.Error(w, "unauthorized", http.StatusUnauthorized)
		}))
		defer upstream.Close()

		fx := newTestFixture(
			t,
			[]store.AccountConfig{{Alias: "acct-a", Email: "a@example.com", Enabled: true}},
			map[string]store.Token{"acct-a": validToken("stale-token-a", "ref-a")},
			upstream.URL,
			upstream.URL,
			oauthSrv.URL,
			upstream.URL,
		)

		proxySrv := httptest.NewServer(fx.server.CloudCodeHandler())
		defer proxySrv.Close()

		req, _ := http.NewRequest(http.MethodPost, proxySrv.URL+"/v1internal:loadCodeAssist", strings.NewReader(`{}`))
		req.Header.Set("Content-Type", "application/json")

		resp, err := proxySrv.Client().Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		resp.Body.Close()

		if resp.StatusCode != http.StatusUnauthorized {
			t.Fatalf("status = %d, want 401", resp.StatusCode)
		}
		if refreshCalls.Load() != 1 {
			t.Fatalf("refreshCalls = %d, want 1", refreshCalls.Load())
		}
		if upstreamCalls.Load() != 2 {
			t.Fatalf("upstreamCalls = %d, want 2", upstreamCalls.Load())
		}
		statuses, _ := fx.router.Snapshot()
		if !statuses[0].AuthError {
			t.Fatalf("acct-a AuthError = false, want true")
		}
	})
}

func TestProxy403TOSViolationQuarantinesAndFailsLoud(t *testing.T) {
	var attempts atomic.Int32
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts.Add(1)
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusForbidden)
		_, _ = w.Write([]byte(`{"error":{"code":403,"message":"Account suspended: TOS_VIOLATION"}}`))
	}))
	defer upstream.Close()

	fx := newTestFixture(
		t,
		[]store.AccountConfig{
			{Alias: "acct-a", Email: "a@example.com", Enabled: true},
			{Alias: "acct-b", Email: "b@example.com", Enabled: true},
		},
		map[string]store.Token{
			"acct-a": validToken("tok-a", "ref-a"),
			"acct-b": validToken("tok-b", "ref-b"),
		},
		upstream.URL,
		upstream.URL,
		"",
		upstream.URL,
	)

	proxySrv := httptest.NewServer(fx.server.CloudCodeHandler())
	defer proxySrv.Close()

	req, _ := http.NewRequest(http.MethodPost, proxySrv.URL+"/v1internal:streamGenerateContent?alt=sse",
		strings.NewReader(`{"model":"gemini-2.5-pro","request":{"labels":{"cascade_id":"c-tos-1"}}}`))
	req.Header.Set("Content-Type", "application/json")

	resp, err := proxySrv.Client().Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusForbidden {
		t.Fatalf("status = %d, want 403", resp.StatusCode)
	}
	if !strings.Contains(string(body), "TOS_VIOLATION") {
		t.Fatalf("body = %q, want TOS_VIOLATION forwarded", string(body))
	}
	if attempts.Load() != 1 {
		t.Fatalf("attempts = %d, want 1 (must not fail over on TOS_VIOLATION)", attempts.Load())
	}

	statuses, _ := fx.router.Snapshot()
	if !statuses[0].Suspended {
		t.Fatalf("acct-a suspended = false, want true")
	}
	if statuses[1].Suspended {
		t.Fatalf("acct-b suspended = true, want false")
	}
}

type repeatByteReader struct {
	remaining int64
	b         byte
}

func (r *repeatByteReader) Read(p []byte) (int, error) {
	if r.remaining <= 0 {
		return 0, io.EOF
	}
	n := int64(len(p))
	if n > r.remaining {
		n = r.remaining
	}
	for i := int64(0); i < n; i++ {
		p[i] = r.b
	}
	r.remaining -= n
	return int(n), nil
}

func TestProxyOversizedBodyStreamsWithoutBuffering(t *testing.T) {
	const oversizedLen = proxy.MaxBufferBytes + 4096

	var gotLen atomic.Int64
	var gotAuth string
	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotAuth = r.Header.Get("Authorization")
		n, err := io.Copy(io.Discard, r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		gotLen.Store(n)
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	}))
	defer upstream.Close()

	fx := newTestFixture(
		t,
		[]store.AccountConfig{{Alias: "acct-a", Email: "a@example.com", Enabled: true}},
		map[string]store.Token{"acct-a": validToken("tok-a", "ref-a")},
		upstream.URL,
		upstream.URL,
		"",
		upstream.URL,
	)

	proxySrv := httptest.NewServer(fx.server.CloudCodeHandler())
	defer proxySrv.Close()

	req, err := http.NewRequest(http.MethodPost, proxySrv.URL+"/v1internal:upload", &repeatByteReader{remaining: oversizedLen, b: 'x'})
	if err != nil {
		t.Fatalf("NewRequest: %v", err)
	}
	req.ContentLength = oversizedLen
	req.Header.Set("Content-Type", "application/octet-stream")

	resp, err := proxySrv.Client().Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if gotLen.Load() != oversizedLen {
		t.Fatalf("upstream received %d bytes, want %d", gotLen.Load(), oversizedLen)
	}
	if gotAuth != "Bearer tok-a" {
		t.Errorf("upstream Authorization = %q, want Bearer tok-a", gotAuth)
	}
}

func TestProxyClientCancelDoesNotTriggerCooldown(t *testing.T) {
	started := make(chan struct{})
	upstreamDone := make(chan struct{})

	upstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		_, _ = io.Copy(io.Discard, r.Body)
		close(started)
		<-r.Context().Done()
		close(upstreamDone)
	}))
	defer upstream.Close()

	fx := newTestFixture(
		t,
		[]store.AccountConfig{{Alias: "acct-a", Email: "a@example.com", Enabled: true}},
		map[string]store.Token{"acct-a": validToken("tok-a", "ref-a")},
		upstream.URL,
		upstream.URL,
		"",
		upstream.URL,
	)

	proxySrv := httptest.NewServer(fx.server.CloudCodeHandler())
	defer proxySrv.Close()

	ctx, cancel := context.WithCancel(context.Background())
	req, _ := http.NewRequestWithContext(ctx, http.MethodPost, proxySrv.URL+"/v1internal:streamGenerateContent?alt=sse",
		bytes.NewBufferString(`{"model":"gemini-2.5-pro","request":{"labels":{"cascade_id":"c-cancel-1"}}}`))
	req.Header.Set("Content-Type", "application/json")

	errCh := make(chan error, 1)
	go func() {
		resp, err := proxySrv.Client().Do(req)
		if resp != nil {
			resp.Body.Close()
		}
		errCh <- err
	}()

	<-started
	cancel()
	<-errCh
	<-upstreamDone

	statuses, _ := fx.router.Snapshot()
	if len(statuses[0].Cooldowns) != 0 {
		t.Fatalf("expected no cooldowns after client cancel, got %v", statuses[0].Cooldowns)
	}
	if statuses[0].Suspended || statuses[0].AuthError {
		t.Fatalf("expected healthy account after client cancel, got %+v", statuses[0])
	}
}

func TestProxyAICodeEndpointSwapsAuth(t *testing.T) {
	var gotPath, gotAuth, gotUA string
	aiUpstream := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotAuth = r.Header.Get("Authorization")
		gotUA = r.Header.Get("User-Agent")
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte(`{"config":"ok"}`))
	}))
	defer aiUpstream.Close()

	fx := newTestFixture(
		t,
		[]store.AccountConfig{{Alias: "acct-a", Email: "a@example.com", Enabled: true}},
		map[string]store.Token{"acct-a": validToken("aicode-tok-a", "ref-a")},
		aiUpstream.URL,
		aiUpstream.URL,
		"",
		aiUpstream.URL,
	)

	proxySrv := httptest.NewServer(fx.server.AICodeHandler())
	defer proxySrv.Close()

	req, _ := http.NewRequest(http.MethodGet, proxySrv.URL+"/v1alpha:fetchConfig", nil)
	req.Header.Set("Authorization", "Bearer original-token")
	req.Header.Set("User-Agent", "agy/2.0.1")

	resp, err := proxySrv.Client().Do(req)
	if err != nil {
		t.Fatalf("Do: %v", err)
	}
	body, _ := io.ReadAll(resp.Body)
	resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d, want 200", resp.StatusCode)
	}
	if gotPath != "/v1alpha:fetchConfig" {
		t.Errorf("path = %q, want /v1alpha:fetchConfig", gotPath)
	}
	if gotAuth != "Bearer aicode-tok-a" {
		t.Errorf("Authorization = %q, want Bearer aicode-tok-a", gotAuth)
	}
	if gotUA != "agy/2.0.1" {
		t.Errorf("User-Agent = %q, want agy/2.0.1", gotUA)
	}
	if string(body) != `{"config":"ok"}` {
		t.Errorf("body = %q, want {\"config\":\"ok\"}", string(body))
	}
}

func TestPatchRemappedIDsNullLabelsDoesNotPanic(t *testing.T) {
	raw := []byte(`{"model":"claude-sonnet-4","request":{"labels":null,"contents":[{"parts":[{"text":"hi"}]}]}}`)
	remap := &router.RemappedIDs{
		CascadeID:    "11111111-1111-4111-8111-111111111111",
		TrajectoryID: "22222222-2222-4222-8222-222222222222",
		SessionID:    "33333333-3333-4333-8333-333333333333",
	}

	got, err := proxy.PatchRemappedIDs(raw, remap)
	if err != nil {
		t.Fatalf("PatchRemappedIDs() error = %v", err)
	}
	if !bytes.Equal(got, raw) {
		t.Fatalf("PatchRemappedIDs() = %s, want untouched %s", string(got), string(raw))
	}
}
