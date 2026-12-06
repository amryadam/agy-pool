package proxy_test

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"regexp"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amryadam/agy-pool/internal/admin"
	"github.com/amryadam/agy-pool/internal/oauth"
	"github.com/amryadam/agy-pool/internal/proxy"
	"github.com/amryadam/agy-pool/internal/quota"
	"github.com/amryadam/agy-pool/internal/router"
	"github.com/amryadam/agy-pool/internal/store"
)

var uuidV4Re = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

type capturedCloudReq struct {
	Path      string
	Auth      string
	UserAgent string
	RawBody   string
}

func extractLabels(t *testing.T, body string) (cascadeID, trajectoryID, sessionID string) {
	t.Helper()
	var parsed struct {
		Request struct {
			Labels struct {
				CascadeID    string `json:"cascade_id"`
				TrajectoryID string `json:"trajectory_id"`
				SessionID    string `json:"sessionId"`
			} `json:"labels"`
		} `json:"request"`
	}
	if err := json.Unmarshal([]byte(body), &parsed); err != nil {
		t.Fatalf("unmarshal upstream request body: %v\nbody: %s", err, body)
	}
	return parsed.Request.Labels.CascadeID, parsed.Request.Labels.TrajectoryID, parsed.Request.Labels.SessionID
}

func TestEndToEndLifecycle(t *testing.T) {
	const (
		origCascadeID    = "11111111-1111-4111-8111-111111111111"
		origTrajectoryID = "22222222-2222-4222-8222-222222222222"
		origSessionID    = "33333333-3333-4333-8333-333333333333"
		clientUA         = "agy/2.4.0 (darwin; arm64)"
		tokenA           = "access-token-a"
		tokenB           = "access-token-b-refreshed"
	)

	resetAt := time.Now().UTC().Add(30 * time.Minute).Truncate(time.Second)

	var (
		mu              sync.Mutex
		oauthRefreshes  int
		cloudReqs       []capturedCloudReq
		quotaReqs       []capturedCloudReq
		aiCodeHits      int
		acctATurnCount  int
		acctBTurnCount  int
	)

	// 1. Boot fake Google OAuth, Cloud Code, and AICode upstreams.
	fakeOAuth := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if err := r.ParseForm(); err != nil {
			http.Error(w, "bad form", http.StatusBadRequest)
			return
		}
		if r.FormValue("refresh_token") != "refresh-b" {
			http.Error(w, `{"error":"invalid_grant"}`, http.StatusBadRequest)
			return
		}
		mu.Lock()
		oauthRefreshes++
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprintf(w, `{"access_token":%q,"token_type":"Bearer","expires_in":3600}`, tokenB)
	}))
	defer fakeOAuth.Close()

	fakeCloudCode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		bodyBytes, _ := io.ReadAll(r.Body)
		rec := capturedCloudReq{
			Path:      r.URL.Path,
			Auth:      r.Header.Get("Authorization"),
			UserAgent: r.Header.Get("User-Agent"),
			RawBody:   string(bodyBytes),
		}

		if r.URL.Path == "/v1internal:retrieveUserQuotaSummary" {
			mu.Lock()
			quotaReqs = append(quotaReqs, rec)
			mu.Unlock()

			w.Header().Set("Content-Type", "application/json")
			_, _ = fmt.Fprintf(w, `{"groups":[{"buckets":[{"bucketId":"3p-5h","window":"5h","resetTime":%q,"remainingFraction":0.0}]}]}`,
				resetAt.Format(time.RFC3339))
			return
		}

		mu.Lock()
		cloudReqs = append(cloudReqs, rec)
		var turn int
		switch rec.Auth {
		case "Bearer " + tokenA:
			acctATurnCount++
			turn = acctATurnCount
		case "Bearer " + tokenB:
			acctBTurnCount++
			turn = acctBTurnCount
		}
		mu.Unlock()

		switch rec.Auth {
		case "Bearer " + tokenA:
			if turn == 1 {
				// Turn 1: succeed on Account A.
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprint(w, "data: {\"turn\":1,\"account\":\"acct-a\"}\n\n")
				return
			}
			// Turn 2: rate-limit Account A.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusTooManyRequests)
			_, _ = fmt.Fprint(w, `{"error":{"code":429,"status":"RESOURCE_EXHAUSTED"}}`)
			return

		case "Bearer " + tokenB:
			if turn <= 2 {
				// Turn 2 failover and Turn 3 pinned: succeed on Account B.
				w.Header().Set("Content-Type", "text/event-stream")
				w.WriteHeader(http.StatusOK)
				_, _ = fmt.Fprintf(w, "data: {\"turn\":%d,\"account\":\"acct-b\"}\n\n", turn+1)
				return
			}
			// Turn 4: Account B returns 403 TOS_VIOLATION.
			w.Header().Set("Content-Type", "application/json")
			w.WriteHeader(http.StatusForbidden)
			_, _ = fmt.Fprint(w, `{"error":{"code":403,"status":"PERMISSION_DENIED","message":"TOS_VIOLATION"}}`)
			return

		default:
			http.Error(w, "unexpected token", http.StatusUnauthorized)
		}
	}))
	defer fakeCloudCode.Close()

	fakeAICode := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		aiCodeHits++
		mu.Unlock()
		w.Header().Set("Content-Type", "application/json")
		_, _ = fmt.Fprint(w, `{"ok":true}`)
	}))
	defer fakeAICode.Close()

	// 2. Wire real store, router, token manager, quota client, proxy, and admin servers.
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	cfg := st.Config()
	cfg.OAuth = store.OAuthConfig{
		ClientID:     "e2e-client-id.apps.googleusercontent.com",
		ClientSecret: "e2e-client-secret",
	}
	cfg.Accounts = []store.AccountConfig{
		{Alias: "acct-a", Email: "a@example.com", Enabled: true},
		{Alias: "acct-b", Email: "b@example.com", Enabled: true},
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	if err := st.SaveToken("acct-a", validToken(tokenA, "refresh-a")); err != nil {
		t.Fatalf("SaveToken(acct-a): %v", err)
	}
	// Give Account B an expired token so Turn 2 failover also exercises fake Google OAuth refresh.
	if err := st.SaveToken("acct-b", store.Token{
		AccessToken:  "stale-token-b",
		TokenType:    "Bearer",
		RefreshToken: "refresh-b",
		Expiry:       time.Now().Add(-time.Minute),
	}); err != nil {
		t.Fatalf("SaveToken(acct-b): %v", err)
	}

	rt := router.New(cfg.Accounts, nil)
	tm := oauth.NewManager(st, fakeOAuth.URL, fakeOAuth.Client())
	qc := quota.NewClient(fakeCloudCode.URL, fakeCloudCode.Client())

	proxySrv, err := proxy.New(proxy.Config{
		CloudCodeUpstream: fakeCloudCode.URL,
		AICodeUpstream:    fakeAICode.URL,
		Router:            rt,
		Tokens:            tm,
		Quota:             qc,
	})
	if err != nil {
		t.Fatalf("proxy.New: %v", err)
	}

	cloudSrv := httptest.NewServer(proxySrv.CloudCodeHandler())
	defer cloudSrv.Close()
	aiSrv := httptest.NewServer(proxySrv.AICodeHandler())
	defer aiSrv.Close()
	adminSrv := httptest.NewServer(admin.NewHandler(st, rt, tm))
	defer adminSrv.Close()

	makeCloudBody := func(turn int) string {
		return fmt.Sprintf(
			`{"model":"claude-sonnet-4-6","request":{"systemInstruction":{"parts":[{"text":"preserve-exact-bytes-turn-%d"}]},"labels":{"cascade_id":%q,"trajectory_id":%q,"sessionId":%q}}}`,
			turn, origCascadeID, origTrajectoryID, origSessionID,
		)
	}

	sendCloudTurn := func(body string) (*http.Response, string) {
		t.Helper()
		req, err := http.NewRequest(http.MethodPost, cloudSrv.URL+"/v1internal:streamGenerateContent?alt=sse", strings.NewReader(body))
		if err != nil {
			t.Fatalf("NewRequest: %v", err)
		}
		req.Header.Set("Authorization", "Bearer agy-local-dummy")
		req.Header.Set("User-Agent", clientUA)
		req.Header.Set("Content-Type", "application/json")
		resp, err := cloudSrv.Client().Do(req)
		if err != nil {
			t.Fatalf("Do: %v", err)
		}
		respBody, err := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if err != nil {
			t.Fatalf("ReadAll: %v", err)
		}
		return resp, string(respBody)
	}

	// Step 1: Turn 1 runs on Account A with original cascade_id untouched (raw bytes preserved).
	turn1Raw := makeCloudBody(1)
	resp1, body1 := sendCloudTurn(turn1Raw)
	if resp1.StatusCode != http.StatusOK {
		t.Fatalf("Turn 1 status = %d, want 200 (body=%s)", resp1.StatusCode, body1)
	}
	if !strings.Contains(body1, `"account":"acct-a"`) {
		t.Fatalf("Turn 1 body = %q, want acct-a", body1)
	}
	mu.Lock()
	if len(cloudReqs) != 1 {
		mu.Unlock()
		t.Fatalf("after Turn 1: cloudReqs = %d, want 1", len(cloudReqs))
	}
	if cloudReqs[0].Auth != "Bearer "+tokenA {
		mu.Unlock()
		t.Fatalf("Turn 1 upstream auth = %q, want Bearer %s", cloudReqs[0].Auth, tokenA)
	}
	if cloudReqs[0].RawBody != turn1Raw {
		mu.Unlock()
		t.Fatalf("Turn 1 raw body modified:\ngot:  %s\nwant: %s", cloudReqs[0].RawBody, turn1Raw)
	}
	mu.Unlock()

	// Step 2: Turn 2 hits 429 on Account A -> triggers retrieveUserQuotaSummary with copied UA
	// -> fails over to Account B with remapped UUIDv4 IDs -> client sees 200 OK SSE.
	resp2, body2 := sendCloudTurn(makeCloudBody(2))
	if resp2.StatusCode != http.StatusOK {
		t.Fatalf("Turn 2 status = %d, want 200 (body=%s)", resp2.StatusCode, body2)
	}
	if !strings.Contains(body2, `"account":"acct-b"`) {
		t.Fatalf("Turn 2 body = %q, want acct-b", body2)
	}

	mu.Lock()
	if oauthRefreshes != 1 {
		mu.Unlock()
		t.Fatalf("oauthRefreshes = %d, want 1", oauthRefreshes)
	}
	if len(quotaReqs) != 1 {
		mu.Unlock()
		t.Fatalf("quotaReqs = %d, want 1", len(quotaReqs))
	}
	if quotaReqs[0].Auth != "Bearer "+tokenA {
		mu.Unlock()
		t.Fatalf("quota lookup auth = %q, want Bearer %s", quotaReqs[0].Auth, tokenA)
	}
	if quotaReqs[0].UserAgent != clientUA {
		mu.Unlock()
		t.Fatalf("quota lookup User-Agent = %q, want %q", quotaReqs[0].UserAgent, clientUA)
	}
	if len(cloudReqs) != 3 {
		mu.Unlock()
		t.Fatalf("after Turn 2: cloudReqs = %d, want 3 (Turn 1 A, Turn 2 A 429, Turn 2 B failover)", len(cloudReqs))
	}
	failoverReq := cloudReqs[2]
	mu.Unlock()

	if failoverReq.Auth != "Bearer "+tokenB {
		t.Fatalf("Turn 2 failover auth = %q, want Bearer %s", failoverReq.Auth, tokenB)
	}
	remapCascade, remapTraj, remapSess := extractLabels(t, failoverReq.RawBody)
	for name, pair := range map[string][2]string{
		"cascade_id":    {remapCascade, origCascadeID},
		"trajectory_id": {remapTraj, origTrajectoryID},
		"sessionId":     {remapSess, origSessionID},
	} {
		if !uuidV4Re.MatchString(pair[0]) {
			t.Fatalf("Turn 2 remapped %s = %q, want UUIDv4", name, pair[0])
		}
		if pair[0] == pair[1] {
			t.Fatalf("Turn 2 remapped %s equals original %q", name, pair[1])
		}
	}

	// Step 3: Turn 3 on cascade_id X stays pinned on Account B with the exact same remapped UUIDv4 IDs.
	resp3, body3 := sendCloudTurn(makeCloudBody(3))
	if resp3.StatusCode != http.StatusOK {
		t.Fatalf("Turn 3 status = %d, want 200 (body=%s)", resp3.StatusCode, body3)
	}
	if !strings.Contains(body3, `"account":"acct-b"`) {
		t.Fatalf("Turn 3 body = %q, want acct-b", body3)
	}
	mu.Lock()
	if len(cloudReqs) != 4 {
		mu.Unlock()
		t.Fatalf("after Turn 3: cloudReqs = %d, want 4", len(cloudReqs))
	}
	turn3Req := cloudReqs[3]
	mu.Unlock()

	if turn3Req.Auth != "Bearer "+tokenB {
		t.Fatalf("Turn 3 auth = %q, want Bearer %s", turn3Req.Auth, tokenB)
	}
	gotCascade3, gotTraj3, gotSess3 := extractLabels(t, turn3Req.RawBody)
	if gotCascade3 != remapCascade || gotTraj3 != remapTraj || gotSess3 != remapSess {
		t.Fatalf("Turn 3 remapped IDs = (%q, %q, %q), want (%q, %q, %q)",
			gotCascade3, gotTraj3, gotSess3, remapCascade, remapTraj, remapSess)
	}

	// Step 4: Account B returns 403 TOS_VIOLATION -> Account B quarantined as suspended,
	// 403 returned directly to client without failover.
	resp4, body4 := sendCloudTurn(makeCloudBody(4))
	if resp4.StatusCode != http.StatusForbidden {
		t.Fatalf("Turn 4 status = %d, want 403 (body=%s)", resp4.StatusCode, body4)
	}
	if !strings.Contains(body4, "TOS_VIOLATION") {
		t.Fatalf("Turn 4 body = %q, want TOS_VIOLATION", body4)
	}
	mu.Lock()
	if len(cloudReqs) != 5 {
		mu.Unlock()
		t.Fatalf("after Turn 4: cloudReqs = %d, want 5 (no failover on TOS_VIOLATION)", len(cloudReqs))
	}
	mu.Unlock()

	// Verify AICode proxy listener is also live and forwarding.
	aiResp, err := aiSrv.Client().Post(aiSrv.URL+"/v1/complete", "application/json", strings.NewReader(`{"model":"gemini-2.5-pro"}`))
	if err != nil {
		t.Fatalf("AICode POST: %v", err)
	}
	_ = aiResp.Body.Close()
	if aiResp.StatusCode != http.StatusOK {
		t.Fatalf("AICode status = %d, want 200", aiResp.StatusCode)
	}
	mu.Lock()
	if aiCodeHits != 1 {
		mu.Unlock()
		t.Fatalf("aiCodeHits = %d, want 1", aiCodeHits)
	}
	mu.Unlock()

	// Step 5: GET /status reflects Account A cooldown, Account B suspended: true, and active pin count.
	statusResp, err := adminSrv.Client().Get(adminSrv.URL + "/status")
	if err != nil {
		t.Fatalf("GET /status: %v", err)
	}
	var status admin.StatusResponse
	if err := json.NewDecoder(statusResp.Body).Decode(&status); err != nil {
		_ = statusResp.Body.Close()
		t.Fatalf("decode /status: %v", err)
	}
	_ = statusResp.Body.Close()

	if statusResp.StatusCode != http.StatusOK || !status.OK {
		t.Fatalf("GET /status code=%d ok=%v, want 200 true", statusResp.StatusCode, status.OK)
	}
	if status.ActivePins != 1 {
		t.Fatalf("status.ActivePins = %d, want 1", status.ActivePins)
	}

	byAlias := make(map[string]router.AccountStatus, len(status.Accounts))
	for _, acct := range status.Accounts {
		byAlias[acct.Alias] = acct.AccountStatus
	}
	acctAStatus, ok := byAlias["acct-a"]
	if !ok {
		t.Fatalf("acct-a missing from /status: %+v", status.Accounts)
	}
	cdA, hasCD := acctAStatus.Cooldowns[router.Group3P]
	if !hasCD || !cdA.Equal(resetAt) {
		t.Fatalf("acct-a Group3P cooldown = %v (present=%v), want %v", cdA, hasCD, resetAt)
	}
	acctBStatus, ok := byAlias["acct-b"]
	if !ok {
		t.Fatalf("acct-b missing from /status: %+v", status.Accounts)
	}
	if !acctBStatus.Suspended {
		t.Fatalf("acct-b suspended = false, want true")
	}

	// Step 6: POST /reload succeeds with 200 OK after config update without crashing.
	updatedCfg := st.Config()
	updatedCfg.Accounts = append(updatedCfg.Accounts, store.AccountConfig{
		Alias:   "acct-c",
		Email:   "c@example.com",
		Enabled: true,
	})
	if err := st.SaveConfig(updatedCfg); err != nil {
		t.Fatalf("SaveConfig(updated): %v", err)
	}

	reloadResp, err := adminSrv.Client().Post(adminSrv.URL+"/reload", "application/json", nil)
	if err != nil {
		t.Fatalf("POST /reload: %v", err)
	}
	reloadBody, _ := io.ReadAll(reloadResp.Body)
	_ = reloadResp.Body.Close()
	if reloadResp.StatusCode != http.StatusOK {
		t.Fatalf("POST /reload status = %d, want 200 (body=%s)", reloadResp.StatusCode, string(reloadBody))
	}
	if !strings.Contains(string(reloadBody), `"ok":true`) {
		t.Fatalf("POST /reload body = %q, want ok:true", string(reloadBody))
	}

	// Confirm reloaded account appears in subsequent /status snapshot.
	statusAfterResp, err := adminSrv.Client().Get(adminSrv.URL + "/status")
	if err != nil {
		t.Fatalf("GET /status after reload: %v", err)
	}
	var statusAfter admin.StatusResponse
	if err := json.NewDecoder(statusAfterResp.Body).Decode(&statusAfter); err != nil {
		_ = statusAfterResp.Body.Close()
		t.Fatalf("decode /status after reload: %v", err)
	}
	_ = statusAfterResp.Body.Close()
	if len(statusAfter.Accounts) != 3 {
		t.Fatalf("accounts after reload = %d, want 3", len(statusAfter.Accounts))
	}
}
