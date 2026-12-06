// Package oauth extracts OAuth client credentials from the local agy binary and manages token refreshes.
package oauth

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"regexp"
	"slices"
	"strings"
)

const (
	// DefaultTokenEndpoint is Google's OAuth2 token refresh endpoint.
	DefaultTokenEndpoint = "https://oauth2.googleapis.com/token"
	// DefaultTokenInfoEndpoint is Google's OAuth2 tokeninfo endpoint.
	DefaultTokenInfoEndpoint = "https://oauth2.googleapis.com/tokeninfo"

	maxOAuthResponseBytes = 1 << 20
)

var (
	clientIDPattern     = regexp.MustCompile(`[0-9]{10,15}-[a-z0-9]{20,40}\.apps\.googleusercontent\.com`)
	clientSecretPattern = regexp.MustCompile(`GOCSPX-[A-Za-z0-9_-]{28}`)
)

// Pair represents a candidate OAuth client ID and client secret.
type Pair struct {
	ClientID     string
	ClientSecret string
}

// TokenResponse represents the JSON response from Google's OAuth2 token endpoint.
type TokenResponse struct {
	AccessToken  string `json:"access_token"`
	TokenType    string `json:"token_type"`
	RefreshToken string `json:"refresh_token"`
	ExpiresIn    int    `json:"expires_in"`
}

type oauthError struct {
	StatusCode  int
	Code        string
	Description string
}

func (e *oauthError) Error() string {
	if e.Code != "" && e.Description != "" {
		return fmt.Sprintf("oauth: token endpoint returned %d (%s: %s)", e.StatusCode, e.Code, e.Description)
	}
	if e.Code != "" {
		return fmt.Sprintf("oauth: token endpoint returned %d (%s)", e.StatusCode, e.Code)
	}
	return fmt.Sprintf("oauth: token endpoint returned %d", e.StatusCode)
}

// ExtractCandidatePairs scans binaryPath for Google OAuth client IDs and 35-character GOCSPX- secrets
// and returns the deduplicated Cartesian product of candidate pairs.
func ExtractCandidatePairs(binaryPath string) ([]Pair, error) {
	if binaryPath == "" {
		return nil, errors.New("oauth: binary path must not be empty")
	}
	data, err := os.ReadFile(binaryPath)
	if err != nil {
		return nil, fmt.Errorf("oauth: read binary %q: %w", binaryPath, err)
	}

	clientIDs := uniqueMatches(clientIDPattern.FindAll(data, -1))
	clientSecrets := uniqueMatches(clientSecretPattern.FindAll(data, -1))
	if len(clientIDs) == 0 || len(clientSecrets) == 0 {
		return nil, nil
	}

	pairs := make([]Pair, 0, len(clientIDs)*len(clientSecrets))
	for _, id := range clientIDs {
		for _, secret := range clientSecrets {
			pairs = append(pairs, Pair{
				ClientID:     id,
				ClientSecret: secret,
			})
		}
	}
	return pairs, nil
}

// FilterPairsByClientID returns only pairs matching clientID, or all pairs if clientID is empty or no pair matches.
func FilterPairsByClientID(pairs []Pair, clientID string) []Pair {
	if clientID == "" {
		return slices.Clone(pairs)
	}
	filtered := make([]Pair, 0, len(pairs))
	for _, p := range pairs {
		if p.ClientID == clientID {
			filtered = append(filtered, p)
		}
	}
	if len(filtered) == 0 {
		return slices.Clone(pairs)
	}
	return filtered
}

// LookupTokenAudience queries tokenInfoEndpoint for the "aud" (client ID) associated with accessToken.
func LookupTokenAudience(ctx context.Context, tokenInfoEndpoint, accessToken string, httpClient *http.Client) (string, error) {
	if accessToken == "" {
		return "", errors.New("oauth: access token must not be empty")
	}
	if tokenInfoEndpoint == "" {
		tokenInfoEndpoint = DefaultTokenInfoEndpoint
	}
	if httpClient == nil {
		httpClient = http.DefaultClient
	}

	u, err := url.Parse(tokenInfoEndpoint)
	if err != nil {
		return "", fmt.Errorf("oauth: parse tokeninfo endpoint: %w", err)
	}
	q := u.Query()
	q.Set("access_token", accessToken)
	u.RawQuery = q.Encode()

	req, err := http.NewRequestWithContext(ctx, http.MethodGet, u.String(), nil)
	if err != nil {
		return "", fmt.Errorf("oauth: build tokeninfo request: %w", err)
	}

	resp, err := httpClient.Do(req)
	if err != nil {
		return "", fmt.Errorf("oauth: tokeninfo request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOAuthResponseBytes))
	if err != nil {
		return "", fmt.Errorf("oauth: read tokeninfo response: %w", err)
	}
	if resp.StatusCode != http.StatusOK {
		return "", fmt.Errorf("oauth: tokeninfo returned %d", resp.StatusCode)
	}

	var parsed struct {
		Aud string `json:"aud"`
	}
	if err := json.Unmarshal(body, &parsed); err != nil {
		return "", fmt.Errorf("oauth: parse tokeninfo response: %w", err)
	}
	if parsed.Aud == "" {
		return "", errors.New("oauth: tokeninfo response missing aud")
	}
	return parsed.Aud, nil
}

// ResolveWorkingPair tests candidate OAuth pairs against tokenEndpoint using refreshToken and returns
// the first pair that yields a valid access token.
func ResolveWorkingPair(ctx context.Context, tokenEndpoint string, pairs []Pair, refreshToken string, httpClient *http.Client) (Pair, TokenResponse, error) {
	if len(pairs) == 0 {
		return Pair{}, TokenResponse{}, errors.New("oauth: no candidate pairs to test")
	}
	if refreshToken == "" {
		return Pair{}, TokenResponse{}, errors.New("oauth: refresh token must not be empty")
	}
	if tokenEndpoint == "" {
		tokenEndpoint = DefaultTokenEndpoint
	}
	if httpClient == nil {
		httpClient = http.DefaultClient
	}

	var lastErr error
	for _, pair := range pairs {
		if err := ctx.Err(); err != nil {
			return Pair{}, TokenResponse{}, err
		}
		tokResp, err := postTokenRefresh(ctx, tokenEndpoint, pair.ClientID, pair.ClientSecret, refreshToken, httpClient)
		if err == nil {
			return pair, tokResp, nil
		}
		lastErr = err
		if ctx.Err() != nil {
			return Pair{}, TokenResponse{}, ctx.Err()
		}
	}

	return Pair{}, TokenResponse{}, fmt.Errorf("oauth: no candidate pair succeeded (tried %d): %w", len(pairs), lastErr)
}

func postTokenRefresh(ctx context.Context, tokenEndpoint, clientID, clientSecret, refreshToken string, httpClient *http.Client) (TokenResponse, error) {
	form := url.Values{
		"client_id":     {clientID},
		"client_secret": {clientSecret},
		"refresh_token": {refreshToken},
		"grant_type":    {"refresh_token"},
	}

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, tokenEndpoint, strings.NewReader(form.Encode()))
	if err != nil {
		return TokenResponse{}, fmt.Errorf("oauth: build token request: %w", err)
	}
	req.Header.Set("Content-Type", "application/x-www-form-urlencoded")

	resp, err := httpClient.Do(req)
	if err != nil {
		return TokenResponse{}, fmt.Errorf("oauth: token request: %w", err)
	}
	defer resp.Body.Close()

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxOAuthResponseBytes))
	if err != nil {
		return TokenResponse{}, fmt.Errorf("oauth: read token response: %w", err)
	}

	if resp.StatusCode != http.StatusOK {
		var errPayload struct {
			Error            string `json:"error"`
			ErrorDescription string `json:"error_description"`
		}
		_ = json.Unmarshal(body, &errPayload)
		return TokenResponse{}, &oauthError{
			StatusCode:  resp.StatusCode,
			Code:        errPayload.Error,
			Description: errPayload.ErrorDescription,
		}
	}

	var tokResp TokenResponse
	if err := json.Unmarshal(body, &tokResp); err != nil {
		return TokenResponse{}, fmt.Errorf("oauth: parse token response: %w", err)
	}
	if tokResp.AccessToken == "" {
		return TokenResponse{}, errors.New("oauth: token response missing access_token")
	}
	return tokResp, nil
}

func uniqueMatches(matches [][]byte) []string {
	seen := make(map[string]struct{}, len(matches))
	out := make([]string, 0, len(matches))
	for _, m := range matches {
		s := string(m)
		if _, ok := seen[s]; ok {
			continue
		}
		seen[s] = struct{}{}
		out = append(out, s)
	}
	return out
}
