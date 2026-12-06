package oauth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/amryadam/agy-pool/internal/events"
	"github.com/amryadam/agy-pool/internal/store"
)

func setupTestStore(t *testing.T, alias string, tok store.Token) *store.Store {
	t.Helper()
	st, err := store.New(t.TempDir())
	if err != nil {
		t.Fatalf("store.New: %v", err)
	}
	cfg := st.Config()
	cfg.OAuth = store.OAuthConfig{
		ClientID:     testClientID1,
		ClientSecret: testClientSecret1,
	}
	cfg.Accounts = []store.AccountConfig{
		{Alias: alias, Email: "user@example.com", Enabled: true},
	}
	if err := st.SaveConfig(cfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	if err := st.SaveToken(alias, tok); err != nil {
		t.Fatalf("SaveToken: %v", err)
	}
	return st
}

func TestManagerRefreshesWithin5MinMargin(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls.Add(1)
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.FormValue("client_id") != testClientID1 ||
			r.FormValue("client_secret") != testClientSecret1 ||
			r.FormValue("refresh_token") != "old-refresh-token" ||
			r.FormValue("grant_type") != "refresh_token" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(TokenResponse{
			AccessToken:  "new-access-token",
			TokenType:    "Bearer",
			RefreshToken: "rotated-refresh-token",
			ExpiresIn:    3600,
		})
	}))
	defer srv.Close()

	st := setupTestStore(t, "primary", store.Token{
		AccessToken:  "expiring-access-token",
		TokenType:    "Bearer",
		RefreshToken: "old-refresh-token",
		Expiry:       time.Now().Add(3 * time.Minute),
	})

	mgr := NewManager(st, srv.URL, srv.Client())
	tok, err := mgr.AccessToken(context.Background(), "primary")
	if err != nil {
		t.Fatalf("AccessToken() error = %v", err)
	}
	if tok != "new-access-token" {
		t.Fatalf("AccessToken() = %q, want %q", tok, "new-access-token")
	}
	if calls.Load() != 1 {
		t.Fatalf("token endpoint calls = %d, want 1", calls.Load())
	}

	// Second call should reuse cached token without hitting the server again.
	tok2, err := mgr.AccessToken(context.Background(), "primary")
	if err != nil {
		t.Fatalf("second AccessToken() error = %v", err)
	}
	if tok2 != "new-access-token" {
		t.Fatalf("second AccessToken() = %q, want %q", tok2, "new-access-token")
	}
	if calls.Load() != 1 {
		t.Fatalf("token endpoint calls after cache hit = %d, want 1", calls.Load())
	}

	// Verify rotated refresh_token was persisted to store.
	persisted, ok := st.Token("primary")
	if !ok {
		t.Fatal("expected persisted token for primary")
	}
	if persisted.RefreshToken != "rotated-refresh-token" {
		t.Fatalf("persisted RefreshToken = %q, want %q", persisted.RefreshToken, "rotated-refresh-token")
	}
	if persisted.AccessToken != "new-access-token" {
		t.Fatalf("persisted AccessToken = %q, want %q", persisted.AccessToken, "new-access-token")
	}
}

func TestManagerSingleflightCoalescesConcurrentRefreshes(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(TokenResponse{
			AccessToken: "coalesced-access-token",
			TokenType:   "Bearer",
			ExpiresIn:   3600,
		})
	}))
	defer srv.Close()

	st := setupTestStore(t, "primary", store.Token{
		AccessToken:  "expired-token",
		TokenType:    "Bearer",
		RefreshToken: "refresh-token-1",
		Expiry:       time.Now().Add(-1 * time.Minute),
	})

	mgr := NewManager(st, srv.URL, srv.Client())

	const goroutines = 10
	var wg sync.WaitGroup
	results := make([]string, goroutines)
	errs := make([]error, goroutines)

	wg.Add(goroutines)
	for i := range goroutines {
		go func(idx int) {
			defer wg.Done()
			results[idx], errs[idx] = mgr.AccessToken(context.Background(), "primary")
		}(i)
	}

	<-started
	// Give remaining goroutines a moment to enter the singleflight wait.
	time.Sleep(50 * time.Millisecond)
	close(release)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("POST count = %d, want 1", calls.Load())
	}
	for i := range goroutines {
		if errs[i] != nil {
			t.Errorf("goroutine %d error = %v", i, errs[i])
		}
		if results[i] != "coalesced-access-token" {
			t.Errorf("goroutine %d token = %q, want %q", i, results[i], "coalesced-access-token")
		}
	}
}

func TestManagerMarksAuthErrorOnInvalidGrant(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_ = json.NewEncoder(w).Encode(map[string]string{
			"error":             "invalid_grant",
			"error_description": "Token has been expired or revoked.",
		})
	}))
	defer srv.Close()

	st := setupTestStore(t, "primary", store.Token{
		AccessToken:  "stale-token",
		TokenType:    "Bearer",
		RefreshToken: "revoked-refresh-token",
		Expiry:       time.Now().Add(-10 * time.Minute),
	})

	mgr := NewManager(st, srv.URL, srv.Client())
	if mgr.HasAuthError("primary") {
		t.Fatal("expected HasAuthError to be false initially")
	}

	_, err := mgr.ForceRefresh(context.Background(), "primary")
	if err == nil {
		t.Fatal("expected error on invalid_grant, got nil")
	}
	if !mgr.HasAuthError("primary") {
		t.Fatal("expected HasAuthError(primary) == true after invalid_grant")
	}

	mgr.ClearAuthError("primary")
	if mgr.HasAuthError("primary") {
		t.Fatal("expected HasAuthError(primary) == false after ClearAuthError")
	}
}

func TestManagerLeaderCancelDoesNotAbortCoalescedWaiter(t *testing.T) {
	t.Parallel()

	var calls atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if calls.Add(1) == 1 {
			close(started)
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(TokenResponse{
			AccessToken:  "survived-access-token",
			TokenType:    "Bearer",
			RefreshToken: "survived-rotated-refresh",
			ExpiresIn:    3600,
		})
	}))
	defer srv.Close()

	st := setupTestStore(t, "primary", store.Token{
		AccessToken:  "expired-token",
		TokenType:    "Bearer",
		RefreshToken: "initial-refresh",
		Expiry:       time.Now().Add(-1 * time.Minute),
	})

	mgr := NewManager(st, srv.URL, srv.Client())

	leaderCtx, cancelLeader := context.WithCancel(context.Background())
	leaderDone := make(chan error, 1)
	go func() {
		_, err := mgr.AccessToken(leaderCtx, "primary")
		leaderDone <- err
	}()

	<-started

	waiterDone := make(chan struct {
		tok string
		err error
	}, 1)
	go func() {
		tok, err := mgr.AccessToken(context.Background(), "primary")
		waiterDone <- struct {
			tok string
			err error
		}{tok: tok, err: err}
	}()

	// Give the waiter a moment to attach to the in-flight refresh, then cancel the leader.
	time.Sleep(50 * time.Millisecond)
	cancelLeader()

	select {
	case err := <-leaderDone:
		if err == nil {
			t.Fatal("expected leader to return context cancellation error, got nil")
		}
	case <-time.After(2 * time.Second):
		t.Fatal("leader did not unblock after context cancellation")
	}

	close(release)

	res := <-waiterDone
	if res.err != nil {
		t.Fatalf("coalesced waiter error = %v, want nil", res.err)
	}
	if res.tok != "survived-access-token" {
		t.Fatalf("coalesced waiter token = %q, want %q", res.tok, "survived-access-token")
	}
	if calls.Load() != 1 {
		t.Fatalf("token endpoint calls = %d, want 1", calls.Load())
	}

	persisted, ok := st.Token("primary")
	if !ok {
		t.Fatal("expected persisted token")
	}
	if persisted.RefreshToken != "survived-rotated-refresh" {
		t.Fatalf("persisted RefreshToken = %q, want %q", persisted.RefreshToken, "survived-rotated-refresh")
	}
}

func TestManagerEmitsTokenRefreshEvent(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(TokenResponse{
			AccessToken: "refreshed-tok",
			TokenType:   "Bearer",
			ExpiresIn:   3600,
		})
	}))
	defer srv.Close()

	st := setupTestStore(t, "primary", store.Token{
		AccessToken:  "old-tok",
		TokenType:    "Bearer",
		RefreshToken: "ref-tok",
		Expiry:       time.Now().Add(-time.Minute),
	})

	evLog := events.NewLog(nil, 10, nil)
	mgr := NewManager(st, srv.URL, srv.Client())
	mgr.SetEvents(evLog)

	if _, err := mgr.AccessToken(context.Background(), "primary"); err != nil {
		t.Fatalf("AccessToken: %v", err)
	}
	recent := evLog.Recent(10)
	if len(recent) != 1 || recent[0].Type != "token_refresh" || recent[0].Alias != "primary" || recent[0].Reason != "refresh" || recent[0].ResetTime == "" {
		t.Fatalf("events = %+v, want single token_refresh event for primary", recent)
	}
}
