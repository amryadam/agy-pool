package main

import (
	"bytes"
	"context"
	"encoding/base64"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/amryadam/agy-pool/internal/admin"
	"github.com/amryadam/agy-pool/internal/router"
	"github.com/amryadam/agy-pool/internal/store"
)

func TestCLIAccountsOrderEnableDisableRemove(t *testing.T) {
	t.Parallel()

	var reloadCalls atomic.Int32
	adminSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodPost && r.URL.Path == "/reload" {
			reloadCalls.Add(1)
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"ok":true}`))
			return
		}
		http.NotFound(w, r)
	}))
	defer adminSrv.Close()

	cfgDir := t.TempDir()
	st, err := store.New(cfgDir)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	cfg := st.Config()
	cfg.Listen.Admin = strings.TrimPrefix(adminSrv.URL, "http://")
	cfg.Accounts = []store.AccountConfig{
		{Alias: "alpha", Email: "alpha@example.com", Enabled: true},
		{Alias: "beta", Email: "beta@example.com", Enabled: true},
		{Alias: "gamma", Email: "gamma@example.com", Enabled: true},
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	for _, a := range cfg.Accounts {
		if err := st.SaveToken(a.Alias, store.Token{
			AccessToken:  "tok-" + a.Alias,
			TokenType:    "Bearer",
			RefreshToken: "ref-" + a.Alias,
			Expiry:       time.Now().UTC().Add(time.Hour),
		}); err != nil {
			t.Fatalf("SaveToken(%s): %v", a.Alias, err)
		}
	}

	runCLI := func(args ...string) (string, error) {
		var stdout, stderr bytes.Buffer
		deps := cliDeps{
			stdout:     &stdout,
			stderr:     &stderr,
			configDir:  cfgDir,
			homeDir:    t.TempDir(),
			httpClient: adminSrv.Client(),
		}
		err := run(context.Background(), args, deps)
		return stdout.String(), err
	}

	// 1. Reorder accounts: gamma, alpha, beta.
	if _, err := runCLI("accounts", "order", "gamma", "alpha", "beta"); err != nil {
		t.Fatalf("accounts order: %v", err)
	}
	if err := st.Reload(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	gotOrder := st.Config().Accounts
	if len(gotOrder) != 3 || gotOrder[0].Alias != "gamma" || gotOrder[1].Alias != "alpha" || gotOrder[2].Alias != "beta" {
		t.Fatalf("order = %+v, want [gamma alpha beta]", gotOrder)
	}

	// 2. Disable beta.
	if _, err := runCLI("accounts", "disable", "beta"); err != nil {
		t.Fatalf("accounts disable: %v", err)
	}
	if err := st.Reload(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if st.Config().Accounts[2].Enabled {
		t.Fatalf("expected beta to be disabled")
	}

	// 3. Re-enable beta.
	if _, err := runCLI("accounts", "enable", "beta"); err != nil {
		t.Fatalf("accounts enable: %v", err)
	}
	if err := st.Reload(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if !st.Config().Accounts[2].Enabled {
		t.Fatalf("expected beta to be enabled")
	}

	// 4. List accounts.
	listOut, err := runCLI("accounts", "list")
	if err != nil {
		t.Fatalf("accounts list: %v", err)
	}
	for _, want := range []string{"gamma", "alpha", "beta", "alpha@example.com"} {
		if !strings.Contains(listOut, want) {
			t.Errorf("accounts list missing %q:\n%s", want, listOut)
		}
	}

	// 5. Remove alpha and confirm both config and token are deleted.
	if _, err := runCLI("accounts", "remove", "alpha"); err != nil {
		t.Fatalf("accounts remove: %v", err)
	}
	if err := st.Reload(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	if len(st.Config().Accounts) != 2 {
		t.Fatalf("accounts count = %d, want 2", len(st.Config().Accounts))
	}
	if _, ok := st.Token("alpha"); ok {
		t.Fatalf("expected token for alpha to be removed")
	}

	if got := reloadCalls.Load(); got != 4 {
		t.Errorf("POST /reload calls = %d, want 4 (order, disable, enable, remove)", got)
	}
}

func TestCLIStatusOnlineAndOffline(t *testing.T) {
	t.Parallel()

	resetAt := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	adminSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet && r.URL.Path == "/status" {
			_ = json.NewEncoder(w).Encode(admin.StatusResponse{
				OK:         true,
				ActivePins: 3,
				Active: map[router.ModelGroup]string{
					router.GroupGemini: "primary",
					router.Group3P:     "third",
				},
				Accounts: []admin.AccountStatusView{
					{
						AccountStatus: router.AccountStatus{
							Alias:   "primary",
							Email:   "primary@example.com",
							Enabled: true,
							Pins:    2,
							Cooldowns: map[router.ModelGroup]time.Time{
								router.Group3P: resetAt,
							},
						},
					},
					{
						AccountStatus: router.AccountStatus{
							Alias:     "backup",
							Email:     "backup@example.com",
							Enabled:   true,
							Suspended: true,
						},
					},
					{
						AccountStatus: router.AccountStatus{
							Alias:   "third",
							Email:   "third@example.com",
							Enabled: true,
							Pins:    1,
						},
					},
				},
			})
			return
		}
		http.NotFound(w, r)
	}))
	defer adminSrv.Close()

	cfgDir := t.TempDir()
	st, err := store.New(cfgDir)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	cfg := st.Config()
	cfg.Listen.Admin = strings.TrimPrefix(adminSrv.URL, "http://")
	cfg.Accounts = []store.AccountConfig{
		{Alias: "primary", Email: "primary@example.com", Enabled: true},
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	var stdout, stderr bytes.Buffer
	err = run(context.Background(), []string{"status"}, cliDeps{
		stdout:     &stdout,
		stderr:     &stderr,
		configDir:  cfgDir,
		homeDir:    t.TempDir(),
		httpClient: adminSrv.Client(),
	})
	if err != nil {
		t.Fatalf("status (online): %v", err)
	}
	for _, want := range []string{"running", "Active: gemini=primary, 3p=third", "Active pins: 3", "ACTIVE", "PINS", "primary", "3p=", "backup", "suspended", "third"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("online status missing %q:\n%s", want, stdout.String())
		}
	}

	// Stop the admin server and verify offline fallback.
	adminSrv.Close()
	stdout.Reset()
	err = run(context.Background(), []string{"status"}, cliDeps{
		stdout:     &stdout,
		stderr:     &stderr,
		configDir:  cfgDir,
		homeDir:    t.TempDir(),
		httpClient: &http.Client{Timeout: 200 * time.Millisecond},
	})
	if err != nil {
		t.Fatalf("status (offline): %v", err)
	}
	for _, want := range []string{"stopped", "primary", "primary@example.com"} {
		if !strings.Contains(stdout.String(), want) {
			t.Errorf("offline status missing %q:\n%s", want, stdout.String())
		}
	}
}

func TestCLIAccountsCaptureResolvesOAuthAndSaves(t *testing.T) {
	t.Parallel()

	const (
		goodClientID     = "123456789012-abcdefghijklmnopqrstuvwxyz012345" + ".apps." + "googleusercontent.com"
		goodClientSecret = "GOCSPX" + "-1234567890123456789012345678"
	)

	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/tokeninfo":
			_ = json.NewEncoder(w).Encode(map[string]string{"aud": goodClientID})
		case "/token":
			_ = r.ParseForm()
			if r.FormValue("client_id") == goodClientID && r.FormValue("client_secret") == goodClientSecret {
				_ = json.NewEncoder(w).Encode(map[string]any{
					"access_token": "fresh-access-token",
					"token_type":   "Bearer",
					"expires_in":   3600,
				})
				return
			}
			w.WriteHeader(http.StatusUnauthorized)
			_, _ = w.Write([]byte(`{"error":"invalid_client"}`))
		default:
			http.NotFound(w, r)
		}
	}))
	defer oauthSrv.Close()

	homeDir := t.TempDir()
	fakeAgyBin := filepath.Join(homeDir, "fake-agy")
	if err := os.WriteFile(fakeAgyBin, []byte("junk "+goodClientID+" "+goodClientSecret+" tail"), 0o755); err != nil {
		t.Fatalf("write fake agy binary: %v", err)
	}

	cfgDir := t.TempDir()
	st, err := store.New(cfgDir)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	cfg := st.Config()
	cfg.AgyBinary = fakeAgyBin
	cfg.Listen.Admin = "127.0.0.1:1" // unreachable; capture should still succeed
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	payloadJSON := `{"token":{"access_token":"old-access","token_type":"Bearer","refresh_token":"ref-123","expiry":"2026-12-06T12:00:00Z"},"auth_method":"consumer","id_token_email":"alice@example.com"}`
	encoded := "go-keyring-base64:" + base64.StdEncoding.EncodeToString([]byte(payloadJSON))

	var stdout, stderr bytes.Buffer
	err = run(context.Background(), []string{"accounts", "capture", "primary"}, cliDeps{
		stdout:            &stdout,
		stderr:            &stderr,
		configDir:         cfgDir,
		homeDir:           homeDir,
		httpClient:        oauthSrv.Client(),
		tokenEndpoint:     oauthSrv.URL + "/token",
		tokenInfoEndpoint: oauthSrv.URL + "/tokeninfo",
		readKeychain: func(service, account string) (string, error) {
			return encoded, nil
		},
	})
	if err != nil {
		t.Fatalf("accounts capture: %v", err)
	}

	if err := st.Reload(); err != nil {
		t.Fatalf("reload: %v", err)
	}
	gotCfg := st.Config()
	if gotCfg.OAuth.ClientID != goodClientID || gotCfg.OAuth.ClientSecret != goodClientSecret {
		t.Errorf("OAuth = %+v, want (%s, %s)", gotCfg.OAuth, goodClientID, goodClientSecret)
	}
	if len(gotCfg.Accounts) != 1 || gotCfg.Accounts[0].Alias != "primary" || gotCfg.Accounts[0].Email != "alice@example.com" {
		t.Errorf("Accounts = %+v, want [primary alice@example.com]", gotCfg.Accounts)
	}
	tok, ok := st.Token("primary")
	if !ok || tok.AccessToken != "fresh-access-token" || tok.RefreshToken != "ref-123" {
		t.Errorf("Token = (%+v, %v), want fresh-access-token / ref-123", tok, ok)
	}
}

func TestCLIServiceInstallPrintsPathSnippet(t *testing.T) {
	t.Parallel()

	homeDir := t.TempDir()
	var stdout, stderr bytes.Buffer
	err := run(context.Background(), []string{"service", "install"}, cliDeps{
		stdout:     &stdout,
		stderr:     &stderr,
		configDir:  t.TempDir(),
		homeDir:    homeDir,
		binaryPath: "/opt/bin/agy-pool",
		runLaunchctl: func(args ...string) error {
			return nil
		},
	})
	if err != nil {
		t.Fatalf("service install: %v", err)
	}
	if !strings.Contains(stdout.String(), `export PATH="$HOME/.local/share/agy-pool/bin:$HOME/.local/bin:$PATH"`) {
		t.Errorf("service install output missing PATH snippet:\n%s", stdout.String())
	}
	if !strings.Contains(stdout.String(), `[ -r "$HOME/.local/share/agy-pool/env.sh" ] && . "$HOME/.local/share/agy-pool/env.sh"`) {
		t.Errorf("service install output missing env.sh source snippet:\n%s", stdout.String())
	}
}

func TestCLIServeStartsAndShutsDownCleanly(t *testing.T) {
	t.Parallel()

	freeAddr := func() string {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen :0: %v", err)
		}
		addr := ln.Addr().String()
		_ = ln.Close()
		return addr
	}

	cloudAddr := freeAddr()
	aiAddr := freeAddr()
	adminAddr := freeAddr()

	cfgDir := t.TempDir()
	st, err := store.New(cfgDir)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	cfg := st.Config()
	cfg.Listen.CloudCode = cloudAddr
	cfg.Listen.AICode = aiAddr
	cfg.Listen.Admin = adminAddr
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var stdout, stderr bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"serve"}, cliDeps{
			stdout:    &stdout,
			stderr:    &stderr,
			configDir: cfgDir,
			homeDir:   t.TempDir(),
		})
	}()

	// Poll /healthz until the daemon is listening.
	client := &http.Client{Timeout: 500 * time.Millisecond}
	deadline := time.Now().Add(3 * time.Second)
	healthy := false
	for time.Now().Before(deadline) {
		resp, err := client.Get("http://" + adminAddr + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				healthy = true
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !healthy {
		cancel()
		t.Fatalf("daemon did not become healthy on %s (serve err=%v)", adminAddr, <-done)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve returned error on graceful shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not shut down within 5s")
	}
}

func TestCLIServeManagesLaunchdEnvAroundListeners(t *testing.T) {
	t.Parallel()

	freeAddr := func() string {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen :0: %v", err)
		}
		addr := ln.Addr().String()
		_ = ln.Close()
		return addr
	}

	cloudAddr := freeAddr()
	aiAddr := freeAddr()
	adminAddr := freeAddr()

	cfgDir := t.TempDir()
	st, err := store.New(cfgDir)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	cfg := st.Config()
	cfg.Listen.CloudCode = cloudAddr
	cfg.Listen.AICode = aiAddr
	cfg.Listen.Admin = adminAddr
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	var calls [][]string
	var unsetWhileListening atomic.Bool
	spyLaunchctl := func(args ...string) error {
		calls = append(calls, append([]string(nil), args...))
		if len(args) == 2 && args[0] == "unsetenv" && args[1] == "CLOUD_CODE_URL" {
			// Verify the Cloud Code listener is still bound when unsetenv runs
			// so kickstart -k restarts cannot race old unsetenv after new setenv.
			if conn, err := net.DialTimeout("tcp", cloudAddr, 200*time.Millisecond); err == nil {
				_ = conn.Close()
				unsetWhileListening.Store(true)
			}
		}
		return nil
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var stdout, stderr bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"serve"}, cliDeps{
			stdout:       &stdout,
			stderr:       &stderr,
			configDir:    cfgDir,
			homeDir:      t.TempDir(),
			runLaunchctl: spyLaunchctl,
		})
	}()

	client := &http.Client{Timeout: 500 * time.Millisecond}
	deadline := time.Now().Add(3 * time.Second)
	healthy := false
	for time.Now().Before(deadline) {
		resp, err := client.Get("http://" + adminAddr + "/healthz")
		if err == nil {
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK {
				healthy = true
				break
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !healthy {
		cancel()
		t.Fatalf("daemon did not become healthy on %s (serve err=%v)", adminAddr, <-done)
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve returned error on graceful shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not shut down within 5s")
	}

	wantSet := "setenv CLOUD_CODE_URL http://" + cloudAddr
	wantUnset := "unsetenv CLOUD_CODE_URL"
	setIdx, unsetIdx := -1, -1
	for i, c := range calls {
		joined := strings.Join(c, " ")
		if joined == wantSet && setIdx == -1 {
			setIdx = i
		}
		if joined == wantUnset {
			unsetIdx = i
		}
	}
	if setIdx == -1 || unsetIdx == -1 || unsetIdx <= setIdx {
		t.Fatalf("launchctl calls = %v, want %q followed by %q", calls, wantSet, wantUnset)
	}
	if !unsetWhileListening.Load() {
		t.Errorf("expected CLOUD_CODE_URL unsetenv to run while Cloud Code listener was still bound")
	}
}

func TestParseAgyVersionAndColdStartUserAgent(t *testing.T) {
	t.Parallel()

	for _, tc := range []struct {
		in   string
		want string
		ok   bool
	}{
		{"agy version 1.2.3\n", "1.2.3", true},
		{"antigravity v0.9.14-rc.1 (abc123)\n", "0.9.14-rc.1", true},
		{"no version here", "", false},
	} {
		got, ok := parseAgyVersion(tc.in)
		if ok != tc.ok || got != tc.want {
			t.Errorf("parseAgyVersion(%q) = (%q, %v), want (%q, %v)", tc.in, got, ok, tc.want, tc.ok)
		}
	}

	fakeBin := filepath.Join(t.TempDir(), "fake-agy")
	script := "#!/bin/sh\necho 'agy version 2.4.6'\n"
	if err := os.WriteFile(fakeBin, []byte(script), 0o755); err != nil {
		t.Fatalf("write fake agy script: %v", err)
	}

	gotUA := detectAgyUserAgent(context.Background(), fakeBin)
	wantUA := "antigravity/cli/2.4.6 (" + runtime.GOOS + "; " + runtime.GOARCH + "; auth_method=consumer)"
	if gotUA != wantUA {
		t.Errorf("detectAgyUserAgent = %q, want %q", gotUA, wantUA)
	}
}

type roundTripFunc func(*http.Request) (*http.Response, error)

func (fn roundTripFunc) RoundTrip(req *http.Request) (*http.Response, error) {
	return fn(req)
}

func TestCLIServeWiresQuotaCacheIntoRouter(t *testing.T) {
	t.Parallel()

	freeAddr := func() string {
		ln, err := net.Listen("tcp", "127.0.0.1:0")
		if err != nil {
			t.Fatalf("listen :0: %v", err)
		}
		addr := ln.Addr().String()
		_ = ln.Close()
		return addr
	}

	cloudAddr := freeAddr()
	aiAddr := freeAddr()
	adminAddr := freeAddr()

	cfgDir := t.TempDir()
	st, err := store.New(cfgDir)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	cfg := st.Config()
	cfg.AgyBinary = ""
	cfg.Listen.CloudCode = cloudAddr
	cfg.Listen.AICode = aiAddr
	cfg.Listen.Admin = adminAddr
	cfg.Accounts = []store.AccountConfig{
		{Alias: "acct1", Email: "acct1@example.com", Enabled: true},
		{Alias: "acct2", Email: "acct2@example.com", Enabled: true},
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	for _, alias := range []string{"acct1", "acct2"} {
		if err := st.SaveToken(alias, store.Token{
			AccessToken:  "tok-" + alias,
			TokenType:    "Bearer",
			RefreshToken: "ref-" + alias,
			Expiry:       time.Now().UTC().Add(time.Hour),
		}); err != nil {
			t.Fatalf("SaveToken(%s): %v", alias, err)
		}
	}

	now := time.Now().UTC()
	untouched := now.Add(7 * 24 * time.Hour).Format(time.RFC3339)
	geminiTicking := now.Add(24 * time.Hour).Format(time.RFC3339)
	thirdPartyTicking := now.Add(6 * time.Hour).Format(time.RFC3339)

	quotaHTTP := &http.Client{
		Timeout: 5 * time.Second,
		Transport: roundTripFunc(func(req *http.Request) (*http.Response, error) {
			if req.URL.Path != "/v1internal:retrieveUserQuotaSummary" {
				return nil, http.ErrNotSupported
			}
			var body string
			switch req.Header.Get("Authorization") {
			case "Bearer tok-acct1":
				body = `{"groups":[{"buckets":[` +
					`{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":1.0,"resetTime":"` + untouched + `"},` +
					`{"bucketId":"3p-weekly","window":"weekly","remainingFraction":0.7,"resetTime":"` + thirdPartyTicking + `"}` +
					`]}]}`
			case "Bearer tok-acct2":
				body = `{"groups":[{"buckets":[` +
					`{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":0.6,"resetTime":"` + geminiTicking + `"},` +
					`{"bucketId":"3p-weekly","window":"weekly","remainingFraction":1.0,"resetTime":"` + untouched + `"}` +
					`]}]}`
			default:
				return &http.Response{
					StatusCode: http.StatusUnauthorized,
					Header:     make(http.Header),
					Body:       io.NopCloser(strings.NewReader(`{}`)),
					Request:    req,
				}, nil
			}
			hdr := make(http.Header)
			hdr.Set("Content-Type", "application/json")
			return &http.Response{
				StatusCode: http.StatusOK,
				Header:     hdr,
				Body:       io.NopCloser(strings.NewReader(body)),
				Request:    req,
			}, nil
		}),
	}

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	var stdout, stderr bytes.Buffer
	done := make(chan error, 1)
	go func() {
		done <- run(ctx, []string{"serve"}, cliDeps{
			stdout:     &stdout,
			stderr:     &stderr,
			configDir:  cfgDir,
			homeDir:    t.TempDir(),
			httpClient: quotaHTTP,
		})
	}()

	client := &http.Client{Timeout: 500 * time.Millisecond}
	deadline := time.Now().Add(3 * time.Second)
	var status admin.StatusResponse
	ready := false
	for time.Now().Before(deadline) {
		resp, err := client.Get("http://" + adminAddr + "/status")
		if err == nil {
			var next admin.StatusResponse
			decErr := json.NewDecoder(resp.Body).Decode(&next)
			_ = resp.Body.Close()
			if resp.StatusCode == http.StatusOK && decErr == nil {
				status = next
				if len(next.Accounts) == 2 && next.Accounts[0].Quota != nil && next.Accounts[1].Quota != nil &&
					next.Active[router.GroupGemini] == "acct2" && next.Active[router.Group3P] == "acct1" {
					ready = true
					break
				}
			}
		}
		time.Sleep(25 * time.Millisecond)
	}
	if !ready {
		cancel()
		var serveErr error
		select {
		case serveErr = <-done:
		case <-time.After(2 * time.Second):
		}
		t.Fatalf("daemon did not converge to smart-ordered status on %s (last status=%+v, serve err=%v)", adminAddr, status, serveErr)
	}

	if status.Active[router.GroupGemini] != "acct2" {
		t.Errorf("Active[gemini] = %q, want %q", status.Active[router.GroupGemini], "acct2")
	}
	if status.Active[router.Group3P] != "acct1" {
		t.Errorf("Active[3p] = %q, want %q", status.Active[router.Group3P], "acct1")
	}
	if status.Accounts[0].Alias != "acct2" {
		t.Errorf("Accounts[0].Alias = %q, want %q", status.Accounts[0].Alias, "acct2")
	}

	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatalf("serve returned error on shutdown: %v", err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("serve did not shut down within 5s")
	}
}
