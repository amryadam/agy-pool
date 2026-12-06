// Package importacct imports the currently signed-in agy account from the macOS Keychain.
package importacct

import (
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"os/exec"
	"strings"
	"time"

	"github.com/amryadam/agy-pool/internal/store"
)

const (
	// KeychainService is the macOS Keychain service name used by agy.
	KeychainService = "gemini"
	// KeychainAccount is the macOS Keychain account name used by agy.
	KeychainAccount = "antigravity"

	goKeyringPrefix = "go-keyring-base64:"
)

// KeychainReader reads a generic password secret from Keychain for the given service and account.
type KeychainReader func(service, account string) (string, error)

// ImportedAccount holds the alias, email, and OAuth token captured from Keychain.
type ImportedAccount struct {
	Alias string
	Email string
	Token store.Token
}

type keyringPayload struct {
	Token struct {
		AccessToken  string    `json:"access_token"`
		TokenType    string    `json:"token_type"`
		RefreshToken string    `json:"refresh_token"`
		Expiry       time.Time `json:"expiry"`
	} `json:"token"`
	AuthMethod   string `json:"auth_method"`
	IDTokenEmail string `json:"id_token_email"`
}

// DecodeGoKeyringPayload decodes a "go-keyring-base64:<b64>" JSON payload into an email and store.Token.
func DecodeGoKeyringPayload(raw string) (email string, tok store.Token, err error) {
	trimmed := strings.TrimSpace(raw)
	if !strings.HasPrefix(trimmed, goKeyringPrefix) {
		return "", store.Token{}, errors.New("importacct: keychain payload missing go-keyring-base64: prefix")
	}

	encoded := strings.TrimPrefix(trimmed, goKeyringPrefix)
	decoded, err := base64.StdEncoding.DecodeString(encoded)
	if err != nil {
		decoded, err = base64.RawStdEncoding.DecodeString(encoded)
		if err != nil {
			return "", store.Token{}, fmt.Errorf("importacct: decode base64 payload: %w", err)
		}
	}

	var payload keyringPayload
	if err := json.Unmarshal(decoded, &payload); err != nil {
		return "", store.Token{}, fmt.Errorf("importacct: parse keychain JSON: %w", err)
	}
	if payload.Token.RefreshToken == "" {
		return "", store.Token{}, errors.New("importacct: keychain payload missing refresh_token")
	}

	tok = store.Token{
		AccessToken:  payload.Token.AccessToken,
		TokenType:    payload.Token.TokenType,
		RefreshToken: payload.Token.RefreshToken,
		Expiry:       payload.Token.Expiry,
	}
	if tok.TokenType == "" {
		tok.TokenType = "Bearer"
	}
	return payload.IDTokenEmail, tok, nil
}

// CaptureCurrentAgy reads the currently signed-in agy credentials from macOS Keychain (gemini/antigravity).
func CaptureCurrentAgy(alias string, readKeychain KeychainReader) (ImportedAccount, error) {
	alias = strings.TrimSpace(alias)
	if alias == "" {
		return ImportedAccount{}, errors.New("importacct: alias must not be empty")
	}
	if readKeychain == nil {
		readKeychain = defaultKeychainReader
	}

	raw, err := readKeychain(KeychainService, KeychainAccount)
	if err != nil {
		return ImportedAccount{}, fmt.Errorf("importacct: read keychain (%s/%s): %w", KeychainService, KeychainAccount, err)
	}

	email, tok, err := DecodeGoKeyringPayload(raw)
	if err != nil {
		return ImportedAccount{}, err
	}

	return ImportedAccount{
		Alias: alias,
		Email: email,
		Token: tok,
	}, nil
}

func defaultKeychainReader(service, account string) (string, error) {
	cmd := exec.Command("security", "find-generic-password", "-s", service, "-a", account, "-w")
	out, err := cmd.Output()
	if err != nil {
		var exitErr *exec.ExitError
		if errors.As(err, &exitErr) {
			if stderr := strings.TrimSpace(string(exitErr.Stderr)); stderr != "" {
				return "", fmt.Errorf("security find-generic-password: %w: %s", err, stderr)
			}
		}
		return "", fmt.Errorf("security find-generic-password: %w", err)
	}
	return strings.TrimSpace(string(out)), nil
}
