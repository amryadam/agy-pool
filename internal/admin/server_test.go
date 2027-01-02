package admin_test

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/amryadam/agy-pool/internal/admin"
	"github.com/amryadam/agy-pool/internal/events"
	"github.com/amryadam/agy-pool/internal/oauth"
	"github.com/amryadam/agy-pool/internal/quota"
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
	if got.Accounts[0].Pins != 1 || got.Accounts[1].Pins != 0 {
		t.Errorf("account pins = [%d, %d], want [1, 0]", got.Accounts[0].Pins, got.Accounts[1].Pins)
	}
	if got.Active[router.GroupGemini] != "primary" || got.Active[router.Group3P] != "primary" {
		t.Errorf("StatusResponse.Active = %+v, want gemini=primary 3p=primary", got.Active)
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

func TestAdminStatusActiveAccountsFollowsCooldownFailover(t *testing.T) {
	accounts := []store.AccountConfig{
		{Alias: "primary", Email: "primary@example.com", Enabled: true},
		{Alias: "backup", Email: "backup@example.com", Enabled: true},
	}
	_, st, rt, tm := newTestEnv(t, accounts)
	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)

	// Pin two conversations on primary, then fail one over to backup on gemini cooldown.
	_, _ = rt.Select("conv-1", router.Group3P)
	_, _ = rt.Select("conv-2", router.GroupGemini)
	_, ok := rt.Failover("conv-2", "primary", router.GroupGemini, now.Add(4*time.Hour))
	if !ok {
		t.Fatalf("expected gemini failover to backup")
	}

	h := admin.NewHandlerWithOptions(admin.Options{
		Store:  st,
		Router: rt,
		Tokens: tm,
		Now:    func() time.Time { return now },
	})

	req := httptest.NewRequest(http.MethodGet, "/status", nil)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	var got admin.StatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal /status: %v", err)
	}

	if got.Active[router.GroupGemini] != "backup" {
		t.Errorf("Active[gemini] = %q, want %q", got.Active[router.GroupGemini], "backup")
	}
	if got.Active[router.Group3P] != "primary" {
		t.Errorf("Active[3p] = %q, want %q", got.Active[router.Group3P], "primary")
	}
	if got.Accounts[0].Pins != 1 || got.Accounts[1].Pins != 1 {
		t.Errorf("pins = [%d, %d], want [1, 1]", got.Accounts[0].Pins, got.Accounts[1].Pins)
	}

	// Put backup into an earlier gemini cooldown than primary; earliest-cooldown fallback selects backup.
	rt.MarkCooldown("backup", router.GroupGemini, now.Add(1*time.Hour))
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/status", nil))

	var got2 admin.StatusResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &got2); err != nil {
		t.Fatalf("unmarshal /status (all cooling): %v", err)
	}
	if got2.Active[router.GroupGemini] != "backup" {
		t.Errorf("Active[gemini] when all cooling = %q, want %q", got2.Active[router.GroupGemini], "backup")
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
		{http.MethodGet, "/quota/refresh"},
		{http.MethodGet, "/accounts/switch"},
		{http.MethodGet, "/accounts/toggle"},
		{http.MethodGet, "/accounts/unsuspend"},
	} {
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, httptest.NewRequest(tc.method, tc.path, nil))
		if rec.Code != http.StatusMethodNotAllowed {
			t.Errorf("%s %s status = %d, want %d", tc.method, tc.path, rec.Code, http.StatusMethodNotAllowed)
		}
	}
}

func TestAdminStatusIncludesQuotaAndEventsNewestFirstCappedAt20(t *testing.T) {
	accounts := []store.AccountConfig{
		{Alias: "primary", Email: "primary@example.com", Enabled: true},
	}
	_, st, rt, tm := newTestEnv(t, accounts)

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	evLog := events.NewLog(nil, 50, func() time.Time { return now })
	for i := 0; i < 25; i++ {
		evLog.Record(events.Event{
			Timestamp: now.Add(time.Duration(i) * time.Second),
			Type:      "cooldown",
			Alias:     "primary",
			Reason:    "429",
		})
	}

	qCache := quota.NewCache()
	qCache.Set("primary", quota.AccountQuota{
		FetchedAt: now,
		Buckets: []quota.BucketSnapshot{
			{BucketID: "gemini-5h", Window: "5h", RemainingFraction: 0.72},
		},
	})

	h := admin.NewHandlerWithOptions(admin.Options{
		Store:  st,
		Router: rt,
		Tokens: tm,
		Cache:  qCache,
		Events: evLog,
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /status = %d, want 200", rec.Code)
	}

	var got admin.StatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal /status: %v", err)
	}
	if len(got.Accounts) != 1 || got.Accounts[0].Quota == nil || len(got.Accounts[0].Quota.Buckets) != 1 {
		t.Fatalf("expected cached quota on accounts[0], got %+v", got.Accounts)
	}
	if got.Accounts[0].Quota.Buckets[0].RemainingFraction != 0.72 {
		t.Errorf("remaining_fraction = %v, want 0.72", got.Accounts[0].Quota.Buckets[0].RemainingFraction)
	}
	if len(got.Events) != 20 {
		t.Fatalf("len(Events) = %d, want 20", len(got.Events))
	}
	if !got.Events[0].Timestamp.Equal(now.Add(24 * time.Second)) {
		t.Errorf("Events[0].Timestamp = %v, want newest (%v)", got.Events[0].Timestamp, now.Add(24*time.Second))
	}
}

func TestAdminQuotaRefreshThrottleAndForce(t *testing.T) {
	accounts := []store.AccountConfig{
		{Alias: "primary", Email: "primary@example.com", Enabled: true},
		{Alias: "backup", Email: "backup@example.com", Enabled: true},
		{Alias: "disabled", Email: "disabled@example.com", Enabled: false},
		{Alias: "suspended", Email: "suspended@example.com", Enabled: true},
	}
	_, st, rt, tm := newTestEnv(t, accounts)
	rt.MarkSuspended("suspended")

	for _, acct := range accounts {
		if err := st.SaveToken(acct.Alias, store.Token{
			AccessToken:  "tok-" + acct.Alias,
			TokenType:    "Bearer",
			RefreshToken: "ref-" + acct.Alias,
			Expiry:       time.Now().UTC().Add(time.Hour),
		}); err != nil {
			t.Fatalf("SaveToken(%s): %v", acct.Alias, err)
		}
	}

	var quotaHits atomic.Int32
	quotaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		quotaHits.Add(1)
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"groups":[{"buckets":[{"bucketId":"gemini-5h","window":"5h","remainingFraction":0.85}]}]}`))
	}))
	defer quotaSrv.Close()

	now := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	qCache := quota.NewCache()
	qClient := quota.NewClient(quotaSrv.URL, quotaSrv.Client())
	qClient.SetCache(qCache)

	h := admin.NewHandlerWithOptions(admin.Options{
		Store:  st,
		Router: rt,
		Tokens: tm,
		Quota:  qClient,
		Cache:  qCache,
		Now:    func() time.Time { return now },
	})

	// 1. Initial POST /quota/refresh hits upstream for primary and backup (skips disabled and suspended).
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/quota/refresh", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("initial POST /quota/refresh = %d, want 200", rec.Code)
	}
	if got := quotaHits.Load(); got != 2 {
		t.Fatalf("initial quota upstream hits = %d, want 2", got)
	}
	var status admin.StatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("unmarshal refresh status: %v", err)
	}
	if status.Accounts[0].Quota == nil || status.Accounts[1].Quota == nil {
		t.Fatalf("expected primary and backup quotas to be populated: %+v", status.Accounts)
	}
	if status.Accounts[2].Quota != nil || status.Accounts[3].Quota != nil {
		t.Errorf("expected disabled and suspended quotas to remain nil: %+v", status.Accounts)
	}

	// 2. Second call 10s later without ?force=true is throttled (zero upstream hits).
	now = now.Add(10 * time.Second)
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodPost, "/quota/refresh", nil))
	if rec2.Code != http.StatusOK {
		t.Fatalf("throttled POST /quota/refresh = %d, want 200", rec2.Code)
	}
	if got := quotaHits.Load(); got != 2 {
		t.Fatalf("throttled quota upstream hits = %d, want 2", got)
	}

	// 3. Call with ?force=true bypasses the 30s throttle.
	rec3 := httptest.NewRecorder()
	h.ServeHTTP(rec3, httptest.NewRequest(http.MethodPost, "/quota/refresh?force=true", nil))
	if rec3.Code != http.StatusOK {
		t.Fatalf("forced POST /quota/refresh = %d, want 200", rec3.Code)
	}
	if got := quotaHits.Load(); got != 4 {
		t.Fatalf("forced quota upstream hits = %d, want 4", got)
	}
}

func TestAdminSwitchAccountPersistsAndRejectsIneligible(t *testing.T) {
	accounts := []store.AccountConfig{
		{Alias: "primary", Email: "primary@example.com", Enabled: true},
		{Alias: "backup", Email: "backup@example.com", Enabled: true},
		{Alias: "disabled", Email: "disabled@example.com", Enabled: false},
		{Alias: "suspended", Email: "suspended@example.com", Enabled: true},
		{Alias: "broken", Email: "broken@example.com", Enabled: true},
	}
	_, st, rt, tm := newTestEnv(t, accounts)
	rt.MarkSuspended("suspended")
	triggerTokenAuthError(t, st, tm, "broken")

	// Pin two conversations on primary and put backup in cooldown.
	if _, ok := rt.Select("conv-a", router.GroupGemini); !ok {
		t.Fatal("Select(conv-a) failed")
	}
	if _, ok := rt.Select("conv-b", router.Group3P); !ok {
		t.Fatal("Select(conv-b) failed")
	}
	rt.MarkCooldown("backup", router.GroupGemini, time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC))

	evLog := events.NewLog(nil, 50, nil)
	h := admin.NewHandlerWithOptions(admin.Options{
		Store:  st,
		Router: rt,
		Tokens: tm,
		Events: evLog,
	})

	postSwitch := func(body string) *httptest.ResponseRecorder {
		rec := httptest.NewRecorder()
		req := httptest.NewRequest(http.MethodPost, "/accounts/switch", strings.NewReader(body))
		req.Header.Set("Content-Type", "application/json")
		h.ServeHTTP(rec, req)
		return rec
	}

	// Reject unknown (400) and disabled/suspended/auth_error (409).
	if rec := postSwitch(`{"alias":"nope"}`); rec.Code != http.StatusBadRequest {
		t.Errorf("switch unknown = %d, want 400", rec.Code)
	}
	if rec := postSwitch(`{"alias":"disabled"}`); rec.Code != http.StatusConflict {
		t.Errorf("switch disabled = %d, want 409", rec.Code)
	}
	if rec := postSwitch(`{"alias":"suspended"}`); rec.Code != http.StatusConflict {
		t.Errorf("switch suspended = %d, want 409", rec.Code)
	}
	if rec := postSwitch(`{"alias":"broken"}`); rec.Code != http.StatusConflict {
		t.Errorf("switch auth_error = %d, want 409", rec.Code)
	}

	// Valid switch to backup promotes it, persists config.json, and records manual_switch event.
	rec := postSwitch(`{"alias":"backup"}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("switch backup = %d, want 200 (body: %s)", rec.Code, rec.Body.String())
	}

	var status admin.StatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("unmarshal switch response: %v", err)
	}
	if status.Accounts[0].Alias != "backup" || status.Accounts[1].Alias != "primary" {
		t.Fatalf("accounts order = %+v, want backup then primary", status.Accounts)
	}
	if len(status.Accounts[0].Cooldowns) != 0 {
		t.Errorf("expected backup cooldown cleared, got %+v", status.Accounts[0].Cooldowns)
	}
	if len(status.Events) != 1 || status.Events[0].Type != "manual_switch" ||
		status.Events[0].From != "primary" || status.Events[0].To != "backup" || status.Events[0].PinsMoved != 2 {
		t.Errorf("events = %+v, want single manual_switch primary->backup pins_moved=2", status.Events)
	}

	// Verify config.json on disk reflects the new order.
	if err := st.Reload(); err != nil {
		t.Fatalf("store.Reload: %v", err)
	}
	diskOrder := st.Config().Accounts
	if diskOrder[0].Alias != "backup" || diskOrder[1].Alias != "primary" {
		t.Errorf("persisted config.json order = %+v, want backup then primary", diskOrder)
	}
}

func TestAdminToggleAndUnsuspend(t *testing.T) {
	accounts := []store.AccountConfig{
		{Alias: "primary", Email: "primary@example.com", Enabled: true},
		{Alias: "backup", Email: "backup@example.com", Enabled: true},
	}
	_, st, rt, tm := newTestEnv(t, accounts)
	rt.MarkSuspended("backup")

	var logBuf bytes.Buffer
	evLog := events.NewLog(&logBuf, 50, nil)
	h := admin.NewHandlerWithOptions(admin.Options{
		Store:  st,
		Router: rt,
		Tokens: tm,
		Events: evLog,
	})

	// 1. Toggle backup disabled -> persisted to config.json and logged.
	toggleRec := httptest.NewRecorder()
	h.ServeHTTP(toggleRec, httptest.NewRequest(http.MethodPost, "/accounts/toggle", strings.NewReader(`{"alias":"backup","enabled":false}`)))
	if toggleRec.Code != http.StatusOK {
		t.Fatalf("POST /accounts/toggle = %d, want 200", toggleRec.Code)
	}
	if err := st.Reload(); err != nil {
		t.Fatalf("store.Reload: %v", err)
	}
	if st.Config().Accounts[1].Enabled {
		t.Errorf("expected backup enabled=false in config.json")
	}

	// 2. Unsuspend backup -> clears suspended flag and logs unsuspended event.
	unsuspRec := httptest.NewRecorder()
	h.ServeHTTP(unsuspRec, httptest.NewRequest(http.MethodPost, "/accounts/unsuspend", strings.NewReader(`{"alias":"backup"}`)))
	if unsuspRec.Code != http.StatusOK {
		t.Fatalf("POST /accounts/unsuspend = %d, want 200", unsuspRec.Code)
	}
	var status admin.StatusResponse
	if err := json.Unmarshal(unsuspRec.Body.Bytes(), &status); err != nil {
		t.Fatalf("unmarshal unsuspend response: %v", err)
	}
	if status.Accounts[1].Suspended {
		t.Errorf("expected backup suspended=false after unsuspend")
	}
	if len(status.Events) != 2 || status.Events[0].Type != "unsuspended" || status.Events[1].Type != "toggle" || status.Events[1].Reason != "disabled" {
		t.Errorf("events = %+v, want [unsuspended, toggle(disabled)]", status.Events)
	}

	// 3. Unknown alias returns 400 for both toggle and unsuspend.
	badToggle := httptest.NewRecorder()
	h.ServeHTTP(badToggle, httptest.NewRequest(http.MethodPost, "/accounts/toggle", strings.NewReader(`{"alias":"missing","enabled":true}`)))
	if badToggle.Code != http.StatusBadRequest {
		t.Errorf("toggle unknown = %d, want 400", badToggle.Code)
	}
	badUnsusp := httptest.NewRecorder()
	h.ServeHTTP(badUnsusp, httptest.NewRequest(http.MethodPost, "/accounts/unsuspend", strings.NewReader(`{"alias":"missing"}`)))
	if badUnsusp.Code != http.StatusBadRequest {
		t.Errorf("unsuspend unknown = %d, want 400", badUnsusp.Code)
	}
}

func TestAdminStatusUsesSmartOrderingPerGroup(t *testing.T) {
	accounts := []store.AccountConfig{
		{Alias: "acct1", Email: "acct1@example.com", Enabled: true},
		{Alias: "acct2", Email: "acct2@example.com", Enabled: true},
	}
	_, st, rt, tm := newTestEnv(t, accounts)

	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	geminiUntouched := now.Add(7 * 24 * time.Hour)
	thirdPartyTicking := now.Add(6 * time.Hour)
	geminiTicking := now.Add(24 * time.Hour)
	thirdPartyUntouched := now.Add(7 * 24 * time.Hour)

	qCache := quota.NewCache()
	qCache.Set("acct1", quota.AccountQuota{
		FetchedAt: now,
		Buckets: []quota.BucketSnapshot{
			{BucketID: "gemini-weekly", Window: "weekly", RemainingFraction: 1.0, ResetTime: &geminiUntouched},
			{BucketID: "3p-weekly", Window: "weekly", RemainingFraction: 0.7, ResetTime: &thirdPartyTicking},
		},
	})
	qCache.Set("acct2", quota.AccountQuota{
		FetchedAt: now,
		Buckets: []quota.BucketSnapshot{
			{BucketID: "gemini-weekly", Window: "weekly", RemainingFraction: 0.6, ResetTime: &geminiTicking},
			{BucketID: "3p-weekly", Window: "weekly", RemainingFraction: 1.0, ResetTime: &thirdPartyUntouched},
		},
	})
	rt.SetQuotaLookup(qCache.LookupGroupQuota)

	h := admin.NewHandlerWithOptions(admin.Options{
		Store:  st,
		Router: rt,
		Tokens: tm,
		Cache:  qCache,
		Now:    func() time.Time { return now },
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /status = %d, want 200", rec.Code)
	}

	var got admin.StatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal /status: %v", err)
	}
	if got.Active[router.GroupGemini] != "acct2" {
		t.Errorf("Active[gemini] = %q, want %q", got.Active[router.GroupGemini], "acct2")
	}
	if got.Active[router.Group3P] != "acct1" {
		t.Errorf("Active[3p] = %q, want %q", got.Active[router.Group3P], "acct1")
	}
	if len(got.Accounts) != 2 || got.Accounts[0].Alias != "acct2" || got.Accounts[1].Alias != "acct1" {
		t.Errorf("Accounts order = %+v, want [acct2 acct1]", got.Accounts)
	}
}

func TestAdminReloadClearsManualSwitchOverride(t *testing.T) {
	accounts := []store.AccountConfig{
		{Alias: "acct1", Email: "acct1@example.com", Enabled: true},
		{Alias: "acct2", Email: "acct2@example.com", Enabled: true},
	}
	_, st, rt, tm := newTestEnv(t, accounts)

	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	geminiUntouched := now.Add(7 * 24 * time.Hour)
	geminiTicking := now.Add(24 * time.Hour)

	qCache := quota.NewCache()
	qCache.Set("acct1", quota.AccountQuota{
		FetchedAt: now,
		Buckets: []quota.BucketSnapshot{
			{BucketID: "gemini-weekly", Window: "weekly", RemainingFraction: 1.0, ResetTime: &geminiUntouched},
		},
	})
	qCache.Set("acct2", quota.AccountQuota{
		FetchedAt: now,
		Buckets: []quota.BucketSnapshot{
			{BucketID: "gemini-weekly", Window: "weekly", RemainingFraction: 0.6, ResetTime: &geminiTicking},
		},
	})
	rt.SetQuotaLookup(qCache.LookupGroupQuota)

	evLog := events.NewLog(nil, 20, nil)
	h := admin.NewHandlerWithOptions(admin.Options{
		Store:  st,
		Router: rt,
		Tokens: tm,
		Cache:  qCache,
		Events: evLog,
		Now:    func() time.Time { return now },
	})

	switchRec := httptest.NewRecorder()
	switchReq := httptest.NewRequest(http.MethodPost, "/accounts/switch", strings.NewReader(`{"alias":"acct1"}`))
	switchReq.Header.Set("Content-Type", "application/json")
	h.ServeHTTP(switchRec, switchReq)
	if switchRec.Code != http.StatusOK {
		t.Fatalf("POST /accounts/switch = %d, want 200 (body: %s)", switchRec.Code, switchRec.Body.String())
	}

	statusRec := httptest.NewRecorder()
	h.ServeHTTP(statusRec, httptest.NewRequest(http.MethodGet, "/status", nil))
	var afterSwitch admin.StatusResponse
	if err := json.Unmarshal(statusRec.Body.Bytes(), &afterSwitch); err != nil {
		t.Fatalf("unmarshal /status after switch: %v", err)
	}
	if afterSwitch.Active[router.GroupGemini] != "acct1" {
		t.Fatalf("Active[gemini] after manual switch = %q, want %q", afterSwitch.Active[router.GroupGemini], "acct1")
	}
	if len(afterSwitch.Events) == 0 || afterSwitch.Events[0].Type != "manual_switch" ||
		afterSwitch.Events[0].From != "acct2" || afterSwitch.Events[0].To != "acct1" {
		t.Fatalf("manual_switch event = %+v, want From=acct2 To=acct1", afterSwitch.Events)
	}

	reloadRec := httptest.NewRecorder()
	h.ServeHTTP(reloadRec, httptest.NewRequest(http.MethodPost, "/reload", nil))
	if reloadRec.Code != http.StatusOK {
		t.Fatalf("POST /reload = %d, want 200 (body: %s)", reloadRec.Code, reloadRec.Body.String())
	}

	statusRec2 := httptest.NewRecorder()
	h.ServeHTTP(statusRec2, httptest.NewRequest(http.MethodGet, "/status", nil))
	var afterReload admin.StatusResponse
	if err := json.Unmarshal(statusRec2.Body.Bytes(), &afterReload); err != nil {
		t.Fatalf("unmarshal /status after reload: %v", err)
	}
	if afterReload.Active[router.GroupGemini] != "acct2" {
		t.Errorf("Active[gemini] after reload = %q, want %q", afterReload.Active[router.GroupGemini], "acct2")
	}
}

func TestAdminStatusActiveSkipsTokenAuthErrorPerGroup(t *testing.T) {
	accounts := []store.AccountConfig{
		{Alias: "acct1", Email: "acct1@example.com", Enabled: true},
		{Alias: "acct2", Email: "acct2@example.com", Enabled: true},
	}
	_, st, rt, tm := newTestEnv(t, accounts)

	now := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	geminiUntouched := now.Add(7 * 24 * time.Hour)
	thirdPartyTicking := now.Add(6 * time.Hour)
	geminiTicking := now.Add(24 * time.Hour)
	thirdPartyUntouched := now.Add(7 * 24 * time.Hour)

	qCache := quota.NewCache()
	qCache.Set("acct1", quota.AccountQuota{
		FetchedAt: now,
		Buckets: []quota.BucketSnapshot{
			{BucketID: "gemini-weekly", Window: "weekly", RemainingFraction: 1.0, ResetTime: &geminiUntouched},
			{BucketID: "3p-weekly", Window: "weekly", RemainingFraction: 0.7, ResetTime: &thirdPartyTicking},
		},
	})
	qCache.Set("acct2", quota.AccountQuota{
		FetchedAt: now,
		Buckets: []quota.BucketSnapshot{
			{BucketID: "gemini-weekly", Window: "weekly", RemainingFraction: 0.6, ResetTime: &geminiTicking},
			{BucketID: "3p-weekly", Window: "weekly", RemainingFraction: 1.0, ResetTime: &thirdPartyUntouched},
		},
	})
	rt.SetQuotaLookup(qCache.LookupGroupQuota)

	// Mark acct1 with a TokenManager-only auth error; it would otherwise win Group3P.
	triggerTokenAuthError(t, st, tm, "acct1")

	h := admin.NewHandlerWithOptions(admin.Options{
		Store:  st,
		Router: rt,
		Tokens: tm,
		Cache:  qCache,
		Now:    func() time.Time { return now },
	})

	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodGet, "/status", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("GET /status = %d, want 200", rec.Code)
	}

	var got admin.StatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("unmarshal /status: %v", err)
	}
	if got.Active[router.GroupGemini] != "acct2" {
		t.Errorf("Active[gemini] = %q, want %q", got.Active[router.GroupGemini], "acct2")
	}
	if got.Active[router.Group3P] != "acct2" {
		t.Errorf("Active[3p] = %q, want %q (acct1 has auth error)", got.Active[router.Group3P], "acct2")
	}
	if len(got.Accounts) != 2 || got.Accounts[0].Alias != "acct2" || got.Accounts[1].Alias != "acct1" || !got.Accounts[1].AuthError {
		t.Errorf("expected [acct2, acct1(auth_error)] in status response: %+v", got.Accounts)
	}

	// Mark top-ranked Gemini account (acct2) with TokenManager auth error and clear acct1;
	// acct2 must move after eligible acct1 in StatusResponse.Accounts.
	tm.ClearAuthError("acct1")
	triggerTokenAuthError(t, st, tm, "acct2")
	rec2 := httptest.NewRecorder()
	h.ServeHTTP(rec2, httptest.NewRequest(http.MethodGet, "/status", nil))
	var got2 admin.StatusResponse
	if err := json.Unmarshal(rec2.Body.Bytes(), &got2); err != nil {
		t.Fatalf("unmarshal second /status: %v", err)
	}
	if len(got2.Accounts) != 2 || got2.Accounts[0].Alias != "acct1" || got2.Accounts[1].Alias != "acct2" || !got2.Accounts[1].AuthError {
		t.Errorf("expected eligible acct1 before auth-errored acct2: %+v", got2.Accounts)
	}
}

func TestAdminQuotaRefreshLiftsCooldownAfterEarlyReset(t *testing.T) {
	accounts := []store.AccountConfig{
		{Alias: "primary", Email: "primary@example.com", Enabled: true},
		{Alias: "backup", Email: "backup@example.com", Enabled: true},
	}
	_, st, _, tm := newTestEnv(t, accounts)
	for _, acct := range accounts {
		if err := st.SaveToken(acct.Alias, store.Token{
			AccessToken:  "tok-" + acct.Alias,
			TokenType:    "Bearer",
			RefreshToken: "ref-" + acct.Alias,
			Expiry:       time.Now().UTC().Add(time.Hour),
		}); err != nil {
			t.Fatalf("SaveToken(%s): %v", acct.Alias, err)
		}
	}

	// Upstream reports primary as fully reset and backup as still exhausted.
	quotaSrv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		fraction := "1"
		if r.Header.Get("Authorization") == "Bearer tok-backup" {
			fraction = "0"
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"groups":[{"buckets":[{"bucketId":"gemini-weekly","window":"weekly","remainingFraction":` + fraction + `}]}]}`))
	}))
	defer quotaSrv.Close()

	qCache := quota.NewCache()
	qClient := quota.NewClient(quotaSrv.URL, quotaSrv.Client())
	qClient.SetCache(qCache)

	// Both accounts were rate limited an hour ago with a reset days away.
	now := time.Now().Add(-time.Hour)
	rt := router.New(accounts, func() time.Time { return now })
	rt.SetQuotaLookup(qCache.LookupGroupQuota)
	until := now.Add(72 * time.Hour)
	rt.MarkCooldown("primary", router.GroupGemini, until)
	rt.MarkCooldown("backup", router.GroupGemini, until)
	now = now.Add(time.Hour)

	h := admin.NewHandlerWithOptions(admin.Options{
		Store: st, Router: rt, Tokens: tm, Quota: qClient, Cache: qCache,
	})
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, httptest.NewRequest(http.MethodPost, "/quota/refresh?force=true", nil))
	if rec.Code != http.StatusOK {
		t.Fatalf("POST /quota/refresh = %d, want 200", rec.Code)
	}
	var status admin.StatusResponse
	if err := json.Unmarshal(rec.Body.Bytes(), &status); err != nil {
		t.Fatalf("unmarshal refresh status: %v", err)
	}
	for _, acct := range status.Accounts {
		_, cooling := acct.Cooldowns[router.GroupGemini]
		if want := acct.Alias == "backup"; cooling != want {
			t.Errorf("%s gemini cooling = %v, want %v", acct.Alias, cooling, want)
		}
	}
}
