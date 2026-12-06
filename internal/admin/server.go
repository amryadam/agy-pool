// Package admin exposes loopback-only HTTP endpoints for liveness,
// routing status inspection, and live configuration reload.
//
//     GET  /healthz -> 200 OK {"ok":true}
//     GET  /status  -> 200 OK StatusResponse (router + OAuth errs)
//     POST /reload  -> reload store -> update router -> clear errs
//                        |-- store error -> 400 (old state kept)
//                        +-- success     -> 200 OK {"ok":true}
package admin

import (
	"encoding/json"
	"net/http"
	"sync"

	"github.com/amryadam/agy-pool/internal/oauth"
	"github.com/amryadam/agy-pool/internal/router"
	"github.com/amryadam/agy-pool/internal/store"
)

// StatusResponse is the JSON payload returned by GET /status.
type StatusResponse struct {
	OK         bool                   `json:"ok"`
	ActivePins int                    `json:"active_pins"`
	Accounts   []router.AccountStatus `json:"accounts"`
}

type okResponse struct {
	OK    bool   `json:"ok"`
	Error string `json:"error,omitempty"`
}

// NewHandler returns an http.Handler serving GET /healthz, GET /status,
// and POST /reload.
//
// Guarantees:
//   - GET /status merges TokenManager auth-error flags into the router snapshot.
//   - POST /reload serializes concurrent reloads and leaves existing in-memory
//     state untouched if disk validation fails.
func NewHandler(st *store.Store, rt *router.Router, tm *oauth.TokenManager) http.Handler {
	var reloadMu sync.Mutex
	mux := http.NewServeMux()
	mux.HandleFunc("GET /healthz", handleHealthz)
	mux.HandleFunc("GET /status", func(w http.ResponseWriter, r *http.Request) {
		handleStatus(w, rt, tm)
	})
	mux.HandleFunc("POST /reload", func(w http.ResponseWriter, r *http.Request) {
		reloadMu.Lock()
		defer reloadMu.Unlock()
		handleReload(w, st, rt, tm)
	})
	return mux
}

func handleHealthz(w http.ResponseWriter, _ *http.Request) {
	writeJSON(w, http.StatusOK, okResponse{OK: true})
}

func handleStatus(w http.ResponseWriter, rt *router.Router, tm *oauth.TokenManager) {
	var (
		accounts   []router.AccountStatus
		activePins int
	)
	if rt != nil {
		accounts, activePins = rt.Snapshot()
	}
	if accounts == nil {
		accounts = []router.AccountStatus{}
	}
	if tm != nil {
		for i := range accounts {
			if tm.HasAuthError(accounts[i].Alias) {
				accounts[i].AuthError = true
			}
		}
	}

	writeJSON(w, http.StatusOK, StatusResponse{
		OK:         true,
		ActivePins: activePins,
		Accounts:   accounts,
	})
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

	// 2. Push reloaded accounts to the router and clear stale auth errors.
	accounts := st.Config().Accounts
	if rt != nil {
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
