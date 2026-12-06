package store_test

import (
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amryadam/agy-pool/internal/store"
)

func TestStoreAtomicSaveAndPermissions(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "agy-pool")

	s, err := store.New(dir)
	if err != nil {
		t.Fatalf("New(%q): %v", dir, err)
	}

	dirInfo, err := os.Stat(dir)
	if err != nil {
		t.Fatalf("Stat(%q): %v", dir, err)
	}
	if perm := dirInfo.Mode().Perm(); perm != 0o700 {
		t.Fatalf("dir perm = %04o, want 0700", perm)
	}

	wantCfg := store.Config{
		Listen: store.ListenConfig{
			CloudCode: "127.0.0.1:9317",
			AICode:    "127.0.0.1:9318",
			Admin:     "127.0.0.1:9319",
		},
		AgyBinary: "/opt/bin/agy",
		OAuth: store.OAuthConfig{
			ClientID:     "test-client-id.apps.googleusercontent.com",
			ClientSecret: "test-client-secret",
		},
		Accounts: []store.AccountConfig{
			{Alias: "primary", Email: "primary@example.com", Enabled: true},
		},
	}
	if err := s.SaveConfig(wantCfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	expiry := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	wantTok := store.Token{
		AccessToken:  "access-1",
		TokenType:    "Bearer",
		RefreshToken: "refresh-1",
		Expiry:       expiry,
	}
	if err := s.SaveToken("primary", wantTok); err != nil {
		t.Fatalf("SaveToken: %v", err)
	}

	for _, name := range []string{"config.json", "tokens.json"} {
		p := filepath.Join(dir, name)
		info, err := os.Stat(p)
		if err != nil {
			t.Fatalf("Stat(%q): %v", p, err)
		}
		if perm := info.Mode().Perm(); perm != 0o600 {
			t.Fatalf("%s perm = %04o, want 0600", name, perm)
		}
	}

	entries, err := os.ReadDir(dir)
	if err != nil {
		t.Fatalf("ReadDir: %v", err)
	}
	for _, entry := range entries {
		if strings.HasPrefix(entry.Name(), ".tmp-") {
			t.Fatalf("unexpected leftover temp file: %s", entry.Name())
		}
	}

	s2, err := store.New(dir)
	if err != nil {
		t.Fatalf("New(reload): %v", err)
	}
	if err := s2.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}

	gotCfg := s2.Config()
	if gotCfg.Listen != wantCfg.Listen {
		t.Fatalf("Listen = %+v, want %+v", gotCfg.Listen, wantCfg.Listen)
	}
	if gotCfg.AgyBinary != wantCfg.AgyBinary {
		t.Fatalf("AgyBinary = %q, want %q", gotCfg.AgyBinary, wantCfg.AgyBinary)
	}
	if gotCfg.OAuth != wantCfg.OAuth {
		t.Fatalf("OAuth = %+v, want %+v", gotCfg.OAuth, wantCfg.OAuth)
	}
	if len(gotCfg.Accounts) != 1 || gotCfg.Accounts[0] != wantCfg.Accounts[0] {
		t.Fatalf("Accounts = %+v, want %+v", gotCfg.Accounts, wantCfg.Accounts)
	}

	gotTok, ok := s2.Token("primary")
	if !ok {
		t.Fatalf("Token(primary) missing after reload")
	}
	if gotTok.AccessToken != wantTok.AccessToken ||
		gotTok.TokenType != wantTok.TokenType ||
		gotTok.RefreshToken != wantTok.RefreshToken ||
		!gotTok.Expiry.Equal(wantTok.Expiry) {
		t.Fatalf("Token = %+v, want %+v", gotTok, wantTok)
	}
}

func TestStoreDefaultListenAndBinary(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "empty-store")

	s, err := store.New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := s.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}

	cfg := s.Config()
	if cfg.Listen.CloudCode != "127.0.0.1:8317" {
		t.Fatalf("Listen.CloudCode = %q, want 127.0.0.1:8317", cfg.Listen.CloudCode)
	}
	if cfg.Listen.AICode != "127.0.0.1:8318" {
		t.Fatalf("Listen.AICode = %q, want 127.0.0.1:8318", cfg.Listen.AICode)
	}
	if cfg.Listen.Admin != "127.0.0.1:8319" {
		t.Fatalf("Listen.Admin = %q, want 127.0.0.1:8319", cfg.Listen.Admin)
	}
	if cfg.AgyBinary != "~/.local/bin/agy" {
		t.Fatalf("AgyBinary = %q, want ~/.local/bin/agy", cfg.AgyBinary)
	}
}

func TestStoreReloadRejectsCorruptJSON(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "corrupt-test")

	s, err := store.New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	wantCfg := store.Config{
		Listen: store.ListenConfig{
			CloudCode: "127.0.0.1:8317",
			AICode:    "127.0.0.1:8318",
			Admin:     "127.0.0.1:8319",
		},
		AgyBinary: "~/.local/bin/agy",
		Accounts: []store.AccountConfig{
			{Alias: "primary", Email: "primary@example.com", Enabled: true},
		},
	}
	if err := s.SaveConfig(wantCfg); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}
	wantTok := store.Token{
		AccessToken:  "valid-access",
		TokenType:    "Bearer",
		RefreshToken: "valid-refresh",
		Expiry:       time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC),
	}
	if err := s.SaveToken("primary", wantTok); err != nil {
		t.Fatalf("SaveToken: %v", err)
	}

	// Corrupt config.json
	cfgPath := filepath.Join(dir, "config.json")
	validCfgBytes, err := os.ReadFile(cfgPath)
	if err != nil {
		t.Fatalf("ReadFile(config.json): %v", err)
	}
	if err := os.WriteFile(cfgPath, []byte("{corrupt"), 0o600); err != nil {
		t.Fatalf("WriteFile(corrupt config): %v", err)
	}
	if err := s.Reload(); err == nil {
		t.Fatalf("Reload() succeeded on corrupt config.json, want error")
	}
	if got := s.Config(); len(got.Accounts) != 1 || got.Accounts[0].Alias != "primary" {
		t.Fatalf("Config changed after failed Reload: %+v", got)
	}
	if tok, ok := s.Token("primary"); !ok || tok.AccessToken != "valid-access" {
		t.Fatalf("Token changed after failed Reload: %+v, ok=%v", tok, ok)
	}

	// Restore valid config.json and corrupt tokens.json
	if err := os.WriteFile(cfgPath, validCfgBytes, 0o600); err != nil {
		t.Fatalf("restore config.json: %v", err)
	}
	tokPath := filepath.Join(dir, "tokens.json")
	if err := os.WriteFile(tokPath, []byte("{corrupt-tokens"), 0o600); err != nil {
		t.Fatalf("WriteFile(corrupt tokens): %v", err)
	}
	if err := s.Reload(); err == nil {
		t.Fatalf("Reload() succeeded on corrupt tokens.json, want error")
	}
	if got := s.Config(); len(got.Accounts) != 1 || got.Accounts[0].Alias != "primary" {
		t.Fatalf("Config changed after corrupt tokens Reload: %+v", got)
	}
	if tok, ok := s.Token("primary"); !ok || tok.AccessToken != "valid-access" {
		t.Fatalf("Token changed after corrupt tokens Reload: %+v, ok=%v", tok, ok)
	}
}

func TestStoreDeleteAccountRemovesBoth(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "delete-test")

	s, err := store.New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}

	if err := s.SaveConfig(store.Config{
		Accounts: []store.AccountConfig{
			{Alias: "primary", Email: "primary@example.com", Enabled: true},
			{Alias: "secondary", Email: "secondary@example.com", Enabled: true},
		},
	}); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	if err := s.SaveToken("primary", store.Token{AccessToken: "tok-1"}); err != nil {
		t.Fatalf("SaveToken(primary): %v", err)
	}
	if err := s.SaveToken("secondary", store.Token{AccessToken: "tok-2"}); err != nil {
		t.Fatalf("SaveToken(secondary): %v", err)
	}

	if err := s.DeleteAccount("primary"); err != nil {
		t.Fatalf("DeleteAccount: %v", err)
	}

	cfg := s.Config()
	if len(cfg.Accounts) != 1 || cfg.Accounts[0].Alias != "secondary" {
		t.Fatalf("Accounts after delete = %+v, want only secondary", cfg.Accounts)
	}
	if _, ok := s.Token("primary"); ok {
		t.Fatalf("Token(primary) still exists in memory after delete")
	}
	if tok, ok := s.Token("secondary"); !ok || tok.AccessToken != "tok-2" {
		t.Fatalf("Token(secondary) = %+v, ok=%v, want tok-2", tok, ok)
	}

	// Verify persisted state on disk
	s2, err := store.New(dir)
	if err != nil {
		t.Fatalf("New(reload): %v", err)
	}
	if err := s2.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	cfg2 := s2.Config()
	if len(cfg2.Accounts) != 1 || cfg2.Accounts[0].Alias != "secondary" {
		t.Fatalf("persisted Accounts = %+v, want only secondary", cfg2.Accounts)
	}
	if _, ok := s2.Token("primary"); ok {
		t.Fatalf("persisted Token(primary) still exists after delete")
	}
	if tok, ok := s2.Token("secondary"); !ok || tok.AccessToken != "tok-2" {
		t.Fatalf("persisted Token(secondary) = %+v, ok=%v, want tok-2", tok, ok)
	}
}

func TestStoreConcurrentAccess(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "concurrent-test")
	s, err := store.New(dir)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	if err := s.SaveConfig(store.Config{
		Accounts: []store.AccountConfig{{Alias: "primary", Email: "p@example.com", Enabled: true}},
	}); err != nil {
		t.Fatalf("SaveConfig: %v", err)
	}

	var wg sync.WaitGroup
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for j := 0; j < 20; j++ {
				_ = s.Config()
				_, _ = s.Token("primary")
				_ = s.SaveToken("primary", store.Token{AccessToken: "tok"})
				_ = s.Reload()
			}
		}()
	}
	wg.Wait()
}
