// Package admin exposes loopback-only HTTP endpoints for liveness,
// routing status inspection, quota refresh, account control, and reload.
//
//     GET  /healthz            -> 200 OK {"ok":true}
//     GET  /status             -> 200 OK StatusResponse
//     POST /reload             -> reload disk -> update router -> 200
//     POST /quota/refresh      -> 30s cache or parallel fetch -> 200
//     POST /accounts/switch    -> promote #1 + remap pins -> 200
//     POST /accounts/toggle    -> persist enabled flag -> 200
//     POST /accounts/unsuspend -> clear suspension -> 200
package admin

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"sync"
	"time"

	"github.com/amryadam/agy-pool/internal/events"
	"github.com/amryadam/agy-pool/internal/oauth"
	"github.com/amryadam/agy-pool/internal/quota"
	"github.com/amryadam/agy-pool/internal/router"
	"github.com/amryadam/agy-pool/internal/store"
)

const (
	quotaRefreshThrottle = 30 * time.Second
	statusEventsLimit    = 20
	maxControlBodyBytes  = 64 << 10
)

// AccountStatusView combines an account's routing status with its latest
// cached quota summary when available.
type AccountStatusView struct {
	router.AccountStatus
	Quota *quota.AccountQuota `json:"quota,omitempty"`
}

// StatusResponse is the JSON payload returned by GET /status and control
// mutation endpoints.
type StatusResponse struct {
	OK         bool                         `json:"ok"`
	ActivePins int                          `json:"active_pins"`
	Active     map[router.ModelGroup]string `json:"active,omitempty"`
	Accounts   []AccountStatusView          `json:"accounts"`
	Events     []events.Event               `json:"events"`
}

// Options configures the loopback admin HTTP handler.
type Options struct {
	Store  *store.Store
	Router *router.Router
	Tokens *oauth.TokenManager
	Quota  *quota.Client
	Cache  *quota.Cache
	Events *events.Log
	Now    func() time.Time
}

type okResponse struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

type aliasRequest struct {
	Alias string `json:"alias"`
}

type toggleRequest struct {
	Alias   string `json:"alias"`
	Enabled bool   `json:"enabled"`
}

// NewHandler returns an http.Handler serving the loopback admin API with the
// core store, router, and token manager dependencies.
func NewHandler(st *store.Store, rt *router.Router, tm *oauth.TokenManager) http.Handler {
	return NewHandlerWithOptions(Options{
		Store:  st,
		Router: rt,
		Tokens: tm,
	})
}

// NewHandlerWithOptions returns an http.Handler serving GET /healthz,
// GET /status, POST /reload, POST /quota/refresh, POST /accounts/switch,
// POST /accounts/toggle, and POST /accounts/unsuspend.
//
// Guarantees:
//   - GET /status merges TokenManager auth-error flags, cached quota, and
//     up to 20 recent events without blocking on upstream HTTP calls.
//   - All mutation endpoints serialize through a single mutex and return
//     updated StatusResponse payloads on success.
func NewHandlerWithOptions(opts Options) http.Handler {
	if opts.Now == nil {
		opts.Now = time.Now
	}

	var reloadMu sync.Mutex
	var refreshMu sync.Mutex
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", handleHealthz)
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, _ *http.Request) {
		writeJSON(w, http.StatusOK, buildStatus(opts))
	})
	mux.HandleFunc("POST /reload", func(w http.ResponseWriter, _ *http.Request) {
		reloadMu.Lock()
		defer reloadMu.Unlock()
		handleReload(w, opts.Store, opts.Router, opts.Tokens)
	})
	mux.HandleFunc("POST /quota/refresh", func(w http.ResponseWriter, r *http.Request) {
		refreshMu.Lock()
		defer refreshMu.Unlock()
		handleQuotaRefresh(w, r, opts)
	})
	mux.HandleFunc("POST /accounts/switch", func(w http.ResponseWriter, r *http.Request) {
		reloadMu.Lock()
		defer reloadMu.Unlock()
		handleAccountSwitch(w, r, opts)
	})
	mux.HandleFunc("POST /accounts/toggle", func(w http.ResponseWriter, r *http.Request) {
		reloadMu.Lock()
		defer reloadMu.Unlock()
		handleAccountToggle(w, r, opts)
	})
	mux.HandleFunc("POST /accounts/unsuspend", func(w http.ResponseWriter, r *http.Request) {
		reloadMu.Lock()
		defer reloadMu.Unlock()
		handleAccountUnsuspend(w, r, opts)
	})
	return mux
}

func handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, okResponse{OK: true})
}

func buildStatus(opts Options) StatusResponse {
	var (
		rawAccounts []router.AccountStatus
		activePins  int
		active      map[router.ModelGroup]string
	)
	now := opts.Now()
	if opts.Router != nil {
		rawAccounts, activePins = opts.Router.SnapshotForGroup(router.GroupGemini)
		mergeTokenAuthErrors(rawAccounts, opts.Tokens)
		rawAccounts = partitionEligibleFirst(rawAccounts, router.GroupGemini, now)

		active = make(map[router.ModelGroup]string, 2)
		if alias := resolveActiveAccountForGroup(rawAccounts, router.GroupGemini, now); alias != "" {
			active[router.GroupGemini] = alias
		}
		thirdPartyAccounts, _ := opts.Router.SnapshotForGroup(router.Group3P)
		mergeTokenAuthErrors(thirdPartyAccounts, opts.Tokens)
		if alias := resolveActiveAccountForGroup(thirdPartyAccounts, router.Group3P, now); alias != "" {
			active[router.Group3P] = alias
		}
		if len(active) == 0 {
			active = nil
		}
	}

	views := make([]AccountStatusView, len(rawAccounts))
	for i, acct := range rawAccounts {
		view := AccountStatusView{AccountStatus: acct}
		if opts.Cache != nil {
			if q, ok := opts.Cache.Get(acct.Alias); ok {
				qCopy := q
				view.Quota = &qCopy
			}
		}
		views[i] = view
	}

	var recent []events.Event
	if opts.Events != nil {
		recent = opts.Events.Recent(statusEventsLimit)
	}
	if recent == nil {
		recent = []events.Event{}
	}

	return StatusResponse{
		OK:         true,
		ActivePins: activePins,
		Active:     active,
		Accounts:   views,
		Events:     recent,
	}
}

func mergeTokenAuthErrors(accounts []router.AccountStatus, tm *oauth.TokenManager) {
	if tm == nil {
		return
	}
	for i := range accounts {
		if tm.HasAuthError(accounts[i].Alias) {
			accounts[i].AuthError = true
		}
	}
}

// partitionEligibleFirst stably moves accounts ineligible for group (including
// TokenManager-only auth errors) after eligible accounts.
func partitionEligibleFirst(accounts []router.AccountStatus, group router.ModelGroup, now time.Time) []router.AccountStatus {
	eligible := make([]router.AccountStatus, 0, len(accounts))
	ineligible := make([]router.AccountStatus, 0)
	for _, acct := range accounts {
		until, cooling := acct.Cooldowns[group]
		if acct.Enabled && !acct.Suspended && !acct.AuthError && (!cooling || !until.After(now)) {
			eligible = append(eligible, acct)
		} else {
			ineligible = append(ineligible, acct)
		}
	}
	return append(eligible, ineligible...)
}

// resolveActiveAccountForGroup selects the active account for group from a
// group-ordered snapshot, falling back to the earliest expiring cooldown when
// every enabled, non-suspended, non-auth-error account is cooling down.
func resolveActiveAccountForGroup(accounts []router.AccountStatus, group router.ModelGroup, now time.Time) string {
	var (
		selected   string
		earliestAt time.Time
	)
	for _, acct := range accounts {
		if !acct.Enabled || acct.Suspended || acct.AuthError {
			continue
		}
		until, cooling := acct.Cooldowns[group]
		if !cooling || !until.After(now) {
			return acct.Alias
		}
		if selected == "" || until.Before(earliestAt) {
			selected = acct.Alias
			earliestAt = until
		}
	}
	return selected
}

func handleReload(w http.ResponseWriter, st *store.Store, rt *router.Router, tm *oauth.TokenManager) {
	if st == nil {
		writeJSON(w, http.StatusInternalServerError, okResponse{
			OK:    false,
			Error: "admin: store is not configured",
		})
		return
	}

	// 1. Validate and swap config.json and tokens.json on disk.
	if err := st.Reload(); err != nil {
		writeJSON(w, http.StatusBadRequest, okResponse{
			OK:    false,
			Error: err.Error(),
		})
		return
	}

	// 2. Clear manual overrides, push reloaded accounts to the router, and clear stale auth errors.
	accounts := st.Config().Accounts
	if rt != nil {
		rt.ClearManualOverride()
		rt.UpdateAccounts(accounts)
		for _, acct := range accounts {
			rt.MarkAuthError(acct.Alias, false)
		}
	}
	if tm != nil {
		for _, acct := range accounts {
			tm.ClearAuthError(acct.Alias)
		}
	}

	writeJSON(w, http.StatusOK, okResponse{OK: true})
}

func handleQuotaRefresh(w http.ResponseWriter, r *http.Request, opts Options) {
	force := r.URL.Query().Get("force") == "true"

	// 1. Return cached status immediately when within the 30s throttle window.
	if !force && opts.Cache != nil {
		last := opts.Cache.LastRefresh()
		if !last.IsZero() && opts.Now().Sub(last) < quotaRefreshThrottle {
			writeJSON(w, http.StatusOK, buildStatus(opts))
			return
		}
	}

	// 2. Fetch quota summaries in parallel for all enabled, non-suspended accounts.
	if opts.Router != nil && opts.Quota != nil && opts.Tokens != nil {
		accounts, _ := opts.Router.Snapshot()
		var wg sync.WaitGroup
		for _, acct := range accounts {
			if !acct.Enabled || acct.Suspended {
				continue
			}
			wg.Add(1)
			go func(alias string) {
				defer wg.Done()
				tok, err := opts.Tokens.AccessToken(r.Context(), alias)
				if err != nil {
					return
				}
				_, _ = opts.Quota.FetchSummary(r.Context(), alias, tok, "")
			}(acct.Alias)
		}
		wg.Wait()
	}

	// 3. Record refresh completion timestamp and return updated status.
	if opts.Cache != nil && r.Context().Err() == nil {
		opts.Cache.MarkRefreshed(opts.Now())
	}
	writeJSON(w, http.StatusOK, buildStatus(opts))
}

func handleAccountSwitch(w http.ResponseWriter, r *http.Request, opts Options) {
	if opts.Store == nil || opts.Router == nil {
		writeJSON(w, http.StatusInternalServerError, okResponse{
			OK:    false,
			Error: "admin: store and router must be configured",
		})
		return
	}

	var req aliasRequest
	if err := decodeJSONBody(r, &req); err != nil || req.Alias == "" {
		writeJSON(w, http.StatusBadRequest, okResponse{
			OK:    false,
			Error: "admin: alias is required",
		})
		return
	}

	// 1. Sync TokenManager auth-error state onto router before switching.
	if opts.Tokens != nil && opts.Tokens.HasAuthError(req.Alias) {
		opts.Router.MarkAuthError(req.Alias, true)
	}

	// 2. Promote alias, clear its cooldowns, and remap active pins.
	prevPrimary, pinsMoved, err := opts.Router.SwitchAll(req.Alias)
	if err != nil {
		status := http.StatusInternalServerError
		switch {
		case errors.Is(err, router.ErrAccountNotFound):
			status = http.StatusBadRequest
		case errors.Is(err, router.ErrAccountDisabled),
			errors.Is(err, router.ErrAccountSuspended),
			errors.Is(err, router.ErrAccountAuthError):
			status = http.StatusConflict
		}
		writeJSON(w, status, okResponse{OK: false, Error: err.Error()})
		return
	}

	// 3. Persist the reordered account priority list to config.json.
	cfg := opts.Store.Config()
	if idx := findAccountIndex(cfg.Accounts, req.Alias); idx > 0 {
		target := cfg.Accounts[idx]
		copy(cfg.Accounts[1:idx+1], cfg.Accounts[0:idx])
		cfg.Accounts[0] = target
	}
	if err := opts.Store.SaveConfig(cfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, okResponse{
			OK:    false,
			Error: err.Error(),
		})
		return
	}

	// 4. Emit manual_switch event and return updated status.
	if opts.Events != nil {
		opts.Events.Record(events.Event{
			Type:      "manual_switch",
			From:      prevPrimary,
			To:        req.Alias,
			PinsMoved: pinsMoved,
		})
	}
	writeJSON(w, http.StatusOK, buildStatus(opts))
}

func handleAccountToggle(w http.ResponseWriter, r *http.Request, opts Options) {
	if opts.Store == nil || opts.Router == nil {
		writeJSON(w, http.StatusInternalServerError, okResponse{
			OK:    false,
			Error: "admin: store and router must be configured",
		})
		return
	}

	var req toggleRequest
	if err := decodeJSONBody(r, &req); err != nil || req.Alias == "" {
		writeJSON(w, http.StatusBadRequest, okResponse{
			OK:    false,
			Error: "admin: alias is required",
		})
		return
	}

	cfg := opts.Store.Config()
	idx := findAccountIndex(cfg.Accounts, req.Alias)
	if idx < 0 {
		writeJSON(w, http.StatusBadRequest, okResponse{
			OK:    false,
			Error: "admin: account not found",
		})
		return
	}

	cfg.Accounts[idx].Enabled = req.Enabled
	if err := opts.Store.SaveConfig(cfg); err != nil {
		writeJSON(w, http.StatusInternalServerError, okResponse{
			OK:    false,
			Error: err.Error(),
		})
		return
	}
	opts.Router.UpdateAccounts(cfg.Accounts)

	reason := "disabled"
	if req.Enabled {
		reason = "enabled"
	}
	if opts.Events != nil {
		opts.Events.Record(events.Event{
			Type:   "toggle",
			Alias:  req.Alias,
			Reason: reason,
		})
	}
	writeJSON(w, http.StatusOK, buildStatus(opts))
}

func handleAccountUnsuspend(w http.ResponseWriter, r *http.Request, opts Options) {
	if opts.Router == nil {
		writeJSON(w, http.StatusInternalServerError, okResponse{
			OK:    false,
			Error: "admin: router must be configured",
		})
		return
	}

	var req aliasRequest
	if err := decodeJSONBody(r, &req); err != nil || req.Alias == "" {
		writeJSON(w, http.StatusBadRequest, okResponse{
			OK:    false,
			Error: "admin: alias is required",
		})
		return
	}

	accounts, _ := opts.Router.Snapshot()
	found := false
	for _, acct := range accounts {
		if acct.Alias == req.Alias {
			found = true
			break
		}
	}
	if !found {
		writeJSON(w, http.StatusBadRequest, okResponse{
			OK:    false,
			Error: "admin: account not found",
		})
		return
	}

	opts.Router.ClearSuspended(req.Alias)
	if opts.Events != nil {
		opts.Events.Record(events.Event{
			Type:  "unsuspended",
			Alias: req.Alias,
		})
	}
	writeJSON(w, http.StatusOK, buildStatus(opts))
}

func findAccountIndex(accounts []store.AccountConfig, alias string) int {
	for i, acct := range accounts {
		if acct.Alias == alias {
			return i
		}
	}
	return -1
}

func decodeJSONBody(r *http.Request, dst any) error {
	if r.Body == nil {
		return errors.New("empty body")
	}
	defer r.Body.Close()
	return json.NewDecoder(io.LimitReader(r.Body, maxControlBodyBytes)).Decode(dst)
}

func writeJSON(w http.ResponseWriter, status int, payload any) {
	data, err := json.Marshal(payload)
	if err != nil {
		http.Error(w, `{"ok":false,"error":"marshal response"}`, http.StatusInternalServerError)
		return
	}
	data = append(data, '\n')
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_, _ = w.Write(data)
}
