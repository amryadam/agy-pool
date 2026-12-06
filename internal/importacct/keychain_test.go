package importacct

import (
	"encoding/base64"
	"testing"
	"time"
)

func TestDecodeGoKeyringPayload(t *testing.T) {
	t.Parallel()

	payloadJSON := `{
  "token": {
    "access_token": "fake-access-token-123",
    "token_type": "Bearer",
    "refresh_token": "fake-refresh-token-456",
    "expiry": "2026-12-06T11:00:00Z",
    "expires_in": 3599
  },
  "auth_method": "consumer",
  "id_token_email": "alice@example.com"
}`
	raw := "go-keyring-base64:" + base64.StdEncoding.EncodeToString([]byte(payloadJSON))

	email, tok, err := DecodeGoKeyringPayload(raw)
	if err != nil {
		t.Fatalf("DecodeGoKeyringPayload() error = %v", err)
	}
	if email != "alice@example.com" {
		t.Errorf("email = %q, want %q", email, "alice@example.com")
	}
	if tok.AccessToken != "fake-access-token-123" {
		t.Errorf("AccessToken = %q, want %q", tok.AccessToken, "fake-access-token-123")
	}
	if tok.TokenType != "Bearer" {
		t.Errorf("TokenType = %q, want %q", tok.TokenType, "Bearer")
	}
	if tok.RefreshToken != "fake-refresh-token-456" {
		t.Errorf("RefreshToken = %q, want %q", tok.RefreshToken, "fake-refresh-token-456")
	}
	wantExpiry := time.Date(2026, 12, 6, 11, 0, 0, 0, time.UTC)
	if !tok.Expiry.Equal(wantExpiry) {
		t.Errorf("Expiry = %v, want %v", tok.Expiry, wantExpiry)
	}

	if _, _, err := DecodeGoKeyringPayload("not-a-keyring-payload"); err == nil {
		t.Fatal("expected error for missing go-keyring-base64 prefix, got nil")
	}
}

func TestCaptureCurrentAgyReadsGeminiAntigravity(t *testing.T) {
	t.Parallel()

	payloadJSON := `{
  "token": {
    "access_token": "captured-access",
    "token_type": "Bearer",
    "refresh_token": "captured-refresh",
    "expiry": "2026-12-06T12:30:00Z"
  },
  "auth_method": "consumer",
  "id_token_email": "bob@example.com"
}`
	raw := "go-keyring-base64:" + base64.StdEncoding.EncodeToString([]byte(payloadJSON))

	var gotService, gotAccount string
	reader := func(service, account string) (string, error) {
		gotService = service
		gotAccount = account
		return raw, nil
	}

	acct, err := CaptureCurrentAgy("secondary", reader)
	if err != nil {
		t.Fatalf("CaptureCurrentAgy() error = %v", err)
	}
	if gotService != "gemini" {
		t.Errorf("service = %q, want %q", gotService, "gemini")
	}
	if gotAccount != "antigravity" {
		t.Errorf("account = %q, want %q", gotAccount, "antigravity")
	}
	if acct.Alias != "secondary" {
		t.Errorf("Alias = %q, want %q", acct.Alias, "secondary")
	}
	if acct.Email != "bob@example.com" {
		t.Errorf("Email = %q, want %q", acct.Email, "bob@example.com")
	}
	if acct.Token.RefreshToken != "captured-refresh" {
		t.Errorf("RefreshToken = %q, want %q", acct.Token.RefreshToken, "captured-refresh")
	}
}
