package oauth

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"sync"
	"time"

	"github.com/amryadam/agy-pool/internal/events"
	"github.com/amryadam/agy-pool/internal/store"
)

const (
	refreshMargin  = 5 * time.Minute
	refreshTimeout = 30 * time.Second
)

type inflightCall struct {
	done  chan struct{}
	token string
	err   error
}

// TokenManager provides valid OAuth access tokens with proactive 5-minute
// refresh and per-alias singleflight coalescing.
//
//     AccessToken(alias)
//       -> read cached token from store
//            |-- expiry > now + 5m -> return cached access token
//            +-- expiring / ForceRefresh -> coalesce by alias
//                 -> POST tokenEndpoint (refresh_token)
//                      |-- 200 OK -> persist 0600 -> clear authError
//                      +-- invalid_grant -> mark authError -> error
//
// Locking: mu guards inflight and authErrors; never held across network I/O.
type TokenManager struct {
	store         *store.Store
	tokenEndpoint string
	httpClient    *http.Client
	now           func() time.Time

	mu         sync.Mutex
	inflight   map[string]*inflightCall
	authErrors map[string]bool
	events     *events.Log
}

// NewManager constructs a TokenManager backed by st.
func NewManager(st *store.Store, tokenEndpoint string, httpClient *http.Client) *TokenManager {
	if tokenEndpoint == "" {
		tokenEndpoint = DefaultTokenEndpoint
	}
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &TokenManager{
		store:         st,
		tokenEndpoint: tokenEndpoint,
		httpClient:    httpClient,
		now:           time.Now,
		inflight:      make(map[string]*inflightCall),
		authErrors:    make(map[string]bool),
	}
}

// SetEvents attaches an optional event log for token_refresh events.
func (m *TokenManager) SetEvents(ev *events.Log) {
	m.mu.Lock()
	m.events = ev
	m.mu.Unlock()
}

func (m *TokenManager) getEvents() *events.Log {
	m.mu.Lock()
	ev := m.events
	m.mu.Unlock()
	return ev
}

// AccessToken returns a valid access token for alias, refreshing if it expires within 5 minutes.
func (m *TokenManager) AccessToken(ctx context.Context, alias string) (string, error) {
	if alias == "" {
		return "", errors.New("oauth: alias must not be empty")
	}
	tok, ok := m.store.Token(alias)
	if !ok {
		return "", fmt.Errorf("oauth: no token stored for account %q", alias)
	}
	if m.isTokenFresh(tok) {
		return tok.AccessToken, nil
	}
	return m.refreshCoalesced(ctx, alias, false)
}

// ForceRefresh unconditionally refreshes the OAuth token for alias, coalescing concurrent calls.
func (m *TokenManager) ForceRefresh(ctx context.Context, alias string) (string, error) {
	if alias == "" {
		return "", errors.New("oauth: alias must not be empty")
	}
	return m.refreshCoalesced(ctx, alias, true)
}

func (m *TokenManager) isTokenFresh(tok store.Token) bool {
	return tok.AccessToken != "" && !tok.Expiry.IsZero() && tok.Expiry.After(m.now().Add(refreshMargin))
}

// HasAuthError reports whether alias has been marked with an authentication error (e.g. invalid_grant).
func (m *TokenManager) HasAuthError(alias string) bool {
	m.mu.Lock()
	defer m.mu.Unlock()
	return m.authErrors[alias]
}

// ClearAuthError clears any recorded authentication error for alias.
func (m *TokenManager) ClearAuthError(alias string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	delete(m.authErrors, alias)
}

func (m *TokenManager) setAuthError(alias string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.authErrors[alias] = true
}

func (m *TokenManager) refreshCoalesced(ctx context.Context, alias string, force bool) (string, error) {
	m.mu.Lock()
	call, ok := m.inflight[alias]
	if !ok {
		call = &inflightCall{done: make(chan struct{})}
		m.inflight[alias] = call
		refreshCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), refreshTimeout)
		go func() {
			defer func() {
				cancel()
				m.mu.Lock()
				delete(m.inflight, alias)
				m.mu.Unlock()
				close(call.done)
			}()
			call.token, call.err = m.doRefresh(refreshCtx, alias, force)
		}()
	}
	m.mu.Unlock()

	select {
	case <-call.done:
		return call.token, call.err
	case <-ctx.Done():
		return "", ctx.Err()
	}
}

func (m *TokenManager) doRefresh(ctx context.Context, alias string, force bool) (string, error) {
	tok, ok := m.store.Token(alias)
	if !ok {
		return "", fmt.Errorf("oauth: no token stored for account %q", alias)
	}
	if !force && m.isTokenFresh(tok) {
		return tok.AccessToken, nil
	}
	if tok.RefreshToken == "" {
		return "", fmt.Errorf("oauth: account %q has no refresh token", alias)
	}

	cfg := m.store.Config()
	if cfg.OAuth.ClientID == "" || cfg.OAuth.ClientSecret == "" {
		return "", errors.New("oauth: client_id and client_secret are not configured")
	}

	tokResp, err := postTokenRefresh(ctx, m.tokenEndpoint, cfg.OAuth.ClientID, cfg.OAuth.ClientSecret, tok.RefreshToken, m.httpClient)
	if err != nil {
		var oerr *oauthError
		if errors.As(err, &oerr) && oerr.Code == "invalid_grant" {
			m.setAuthError(alias)
		}
		return "", fmt.Errorf("oauth: refresh %q: %w", alias, err)
	}

	updated := store.Token{
		AccessToken:  tokResp.AccessToken,
		TokenType:    tokResp.TokenType,
		RefreshToken: tok.RefreshToken,
	}
	if updated.TokenType == "" {
		if tok.TokenType != "" {
			updated.TokenType = tok.TokenType
		} else {
			updated.TokenType = "Bearer"
		}
	}
	if tokResp.RefreshToken != "" {
		updated.RefreshToken = tokResp.RefreshToken
	}
	if tokResp.ExpiresIn > 0 {
		updated.Expiry = m.now().UTC().Add(time.Duration(tokResp.ExpiresIn) * time.Second)
	}

	if err := m.store.SaveToken(alias, updated); err != nil {
		return "", fmt.Errorf("oauth: persist refreshed token for %q: %w", alias, err)
	}

	m.ClearAuthError(alias)
	if ev := m.getEvents(); ev != nil {
		resetTime := ""
		if !updated.Expiry.IsZero() {
			resetTime = updated.Expiry.UTC().Format(time.RFC3339)
		}
		ev.Record(events.Event{
			Type:      "token_refresh",
			Alias:     alias,
			Reason:    "refresh",
			ResetTime: resetTime,
		})
	}
	return updated.AccessToken, nil
}
