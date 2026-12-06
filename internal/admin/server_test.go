package admin_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/amryadam/agy-pool/internal/admin"
	"github.com/amryadam/agy-pool/internal/oauth"
	"github.com/amryadam/agy-pool/internal/router"
	"github.com/amryadam/agy-pool/internal/store"
)

func newTestEnv(t *testing.T, accounts []store.AccountConfig) (string, *store.Store, *router.Router, *oauth.TokenManager) {
	t.Helper()

	dir := t.TempDir()
	st, err := store.New(dir)
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	cfg := st.Config()
	cfg.OAuth = store.OAuthConfig{
		ClientID:     "test-client-id",
		ClientSecret: "test-client-secret",
	}
	cfg.Accounts = accounts
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("store.SaveConfig: %v", err)
	}

	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	rt := router.New(accounts, func() time.Time { return now })

	oauthSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":"invalid_grant","error_description":"token revoked"}`))
	}))
	t.Cleanup(oauthSrv.Close)

	tm := oauth.NewManager(st, oauthSrv.URL, oauthSrv.Client())
	return dir, st, rt, tm
}

func triggerTokenAuthError(t *testing.T, st *store.Store, tm *oauth.TokenManager, alias string) {
	t.Helper()
	err := st.SaveToken(alias, store.Token{
		AccessToken:  "expired-access",
		TokenType:    "Bearer",
		RefreshToken: "revoked-refresh",
		Expiry:       time.Now().Add(-time.Hour),
	})
	if err != nil {
		t.Fatalf("SaveToken(%q): %v", alias, err)
	}
	if _, err := tm.ForceRefresh(context.Background(), alias); err == nil {
		t.Fatalf("expected ForceRefresh(%q) to fail with invalid_grant", alias)
	}
	if !tm.HasAuthError(alias) {
		t.Fatalf("expected TokenManager.HasAuthError(%q) to be true", alias)
	}
}

func TestAdminHealthzReturns200(t *testing.T) {
	_, st, rt, tm := newTestEnv(t, nil)
	h := admin.NewHandler(st, rt, tm)

	req := httptest.NewRequest(http.MethodGet, "/healthz", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /healthz status = %d, want %d", rec.Code, http.StatusOK)
	}
}

func TestAdminStatusReturnsJSONSnapshot(t *testing.T) {
	accounts := []store.AccountConfig{
		{Alias: "primary", Email: "primary@example.com", Enabled: true},
		{Alias: "backup", Email: "backup@example.com", Enabled: true},
		{Alias: "disabled", Email: "disabled@example.com", Enabled: false},
	}
	_, st, rt, tm := newTestEnv(t, accounts)

	// Create one active pin on primary.
	dec, ok := rt.Select("conv-1", router.GroupGemini)
	if !ok || dec.Alias != "primary" {
		t.Fatalf("Select(conv-1) = (%+v, %v), want primary", dec, ok)
	}

	// Put primary into a 3P cooldown and mark backup suspended.
	cooldownUntil := time.Date(2026, 12, 6, 11, 0, 0, 0, time.UTC)
	rt.MarkCooldown("primary", router.Group3P, cooldownUntil)
	rt.MarkSuspended("backup")

	// Mark an OAuth auth error on disabled only inside TokenManager (not Router)
	// to verify /status merges TokenManager auth-error state.
	triggerTokenAuthError(t, st, tm, "disabled")

	h := admin.NewHandler(st, rt, tm)

	req := httptest.NewRequest(http.MethodGet, "/status", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusOK {
		t.Fatalf("GET /status status = %d, want %d", rec.Code, http.StatusOK)
	}

	var got admin.StatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal /status response: %v (body: %s)", err, rec.Body.String())
	}

	if !got.OK {
		t.Errorf("StatusResponse.OK = false, want true")
	}
	if got.ActivePins != 1 {
		t.Errorf("StatusResponse.ActivePins = %d, want 1", got.ActivePins)
	}
	if len(got.Accounts) != 3 {
		t.Fatalf("len(StatusResponse.Accounts) = %d, want 3", len(got.Accounts))
	}

	if got.Accounts[0].Alias != "primary" || !got.Accounts[0].Enabled || got.Accounts[0].Suspended || got.Accounts[0].AuthError {
		t.Errorf("accounts[0] = %+v, unexpected state", got.Accounts[0])
	}
	if !got.Accounts[0].Cooldowns[router.Group3P].Equal(cooldownUntil) {
		t.Errorf("accounts[0].Cooldowns[3p] = %v, want %v", got.Accounts[0].Cooldowns[router.Group3P], cooldownUntil)
	}

	if got.Accounts[1].Alias != "backup" || !got.Accounts[1].Suspended {
		t.Errorf("accounts[1] = %+v, want backup suspended=true", got.Accounts[1])
	}

	if got.Accounts[2].Alias != "disabled" || got.Accounts[2].Enabled || !got.Accounts[2].AuthError {
		t.Errorf("accounts[2] = %+v, want disabled enabled=false auth_error=true", got.Accounts[2])
	}
}

func TestAdminReloadUpdatesAccountsWithoutCrash(t *testing.T) {
	initial := []store.AccountConfig{
		{Alias: "primary", Email: "primary@example.com", Enabled: true},
	}
	dir, st, rt, tm := newTestEnv(t, initial)

	// Mark stale auth errors on primary in both router and token manager.
	rt.MarkAuthError("primary", true)
	triggerTokenAuthError(t, st, tm, "primary")

	h := admin.NewHandler(st, rt, tm)

	// 1. Write updated valid config.json with a second account and POST /reload.
	updatedCfg := st.Config()
	updatedCfg.Accounts = []store.AccountConfig{
		{Alias: "primary", Email: "primary@example.com", Enabled: true},
		{Alias: "backup", Email: "backup@example.com", Enabled: true},
	}
	cfgBytes, err := json.MarshalIndent(updatedCfg, "", "  ")
	if err != nil {
		t.Fatalf("marshal updated config: %v", err)
	}
	cfgPath := filepath.Join(dir, "config.json")
	if err := os.WriteFile(cfgPath, cfgBytes, 0o600); err != nil {
		t.Fatalf("write updated config.json: %v", err)
	}

	reloadReq := httptest.NewRequest(http.MethodPost, "/reload", nil)
	reloadRec := httptest.NewRecorder()
	h.ServeHTTP(reloadRec, reloadReq)

	if reloadRec.Code != http.StatusOK {
		t.Fatalf("POST /reload (valid) status = %d, want %d (body: %s)", reloadRec.Code, http.StatusOK, reloadRec.Body.String())
	}

	if tm.HasAuthError("primary") {
		t.Errorf("expected TokenManager auth error for primary to be cleared on reload")
	}

	// Verify /status reflects both accounts and cleared auth error.
	statusRec := httptest.NewRecorder()
	h.ServeHTTP(statusRec, httptest.NewRequest(http.MethodGet, "/status", nil))
	if statusRec.Code != http.StatusOK {
		t.Fatalf("GET /status after reload status = %d, want %d", statusRec.Code, http.StatusOK)
	}
	var statusAfterValid admin.StatusResponse
	if err := json.Unmarshal(statusRec.Body.Bytes(), &statusAfterValid); err != nil {
		t.Fatalf("unmarshal /status after valid reload: %v", err)
	}
	if len(statusAfterValid.Accounts) != 2 {
		t.Fatalf("len(Accounts) after valid reload = %d, want 2", len(statusAfterValid.Accounts))
	}
	if statusAfterValid.Accounts[0].Alias != "primary" || statusAfterValid.Accounts[0].AuthError {
		t.Errorf("accounts[0] after reload = %+v, want primary with auth_error=false", statusAfterValid.Accounts[0])
	}
	if statusAfterValid.Accounts[1].Alias != "backup" {
		t.Errorf("accounts[1] after reload = %+v, want backup", statusAfterValid.Accounts[1])
	}

	// 2. Write invalid JSON to config.json and POST /reload -> 400 preserving old state.
	if err := os.WriteFile(cfgPath, []byte(`{"accounts": [broken json`), 0o600); err != nil {
		t.Fatalf("write invalid config.json: %v", err)
	}

	badRec := httptest.NewRecorder()
	h.ServeHTTP(badRec, httptest.NewRequest(http.MethodPost, "/reload", nil))
	if badRec.Code != http.StatusBadRequest {
		t.Fatalf("POST /reload (invalid JSON) status = %d, want %d (body: %s)", badRec.Code, http.StatusBadRequest, badRec.Body.String())
	}

	// Verify old in-memory accounts are preserved.
	statusAfterBadRec := httptest.NewRecorder()
	h.ServeHTTP(statusAfterBadRec, httptest.NewRequest(http.MethodGet, "/status", nil))
	if statusAfterBadRec.Code != http.StatusOK {
		t.Fatalf("GET /status after bad reload status = %d, want %d", statusAfterBadRec.Code, http.StatusOK)
	}
	var statusAfterBad admin.StatusResponse
	if err := json.Unmarshal(statusAfterBadRec.Body.Bytes(), &statusAfterBad); err != nil {
		t.Fatalf("unmarshal /status after bad reload: %v", err)
	}
	if len(statusAfterBad.Accounts) != 2 {
		t.Fatalf("len(Accounts) after bad reload = %d, want 2 (old state preserved)", len(statusAfterBad.Accounts))
	}
	if statusAfterBad.Accounts[0].Alias != "primary" || statusAfterBad.Accounts[1].Alias != "backup" {
		t.Errorf("accounts after bad reload = %+v, want [primary backup]", statusAfterBad.Accounts)
	}
}

func TestAdminMethodNotAllowed(t *testing.T) {
	_, st, rt, tm := newTestEnv(t, nil)
	h := admin.NewHandler(st, rt, tm)

	for _, tc := range []struct {
		method string
		path   string
	}{
		{http.MethodPost, "/healthz"},
		{http.MethodPost, "/status"},
		{http.MethodGet, "/reload"},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s status = %d, want %d", tc.method, tc.path, rec.Code, http.StatusMethodNotAllowed)
		}
	}
}
