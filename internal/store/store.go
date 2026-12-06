// Package store provides mutex-protected, atomic 0600 persistence for agy-pool config and OAuth tokens.
package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"time"
)

const (
	// DefaultCloudCodeListen is the default loopback address for the Cloud Code proxy.
	DefaultCloudCodeListen = "127.0.0.1:8317"
	// DefaultAICodeListen is the default loopback address for the AICode proxy.
	DefaultAICodeListen = "127.0.0.1:8318"
	// DefaultAdminListen is the default loopback address for the local admin API.
	DefaultAdminListen = "127.0.0.1:8319"
	// DefaultAgyBinary is the default path to the user's agy binary.
	DefaultAgyBinary = "~/.local/bin/agy"

	configFileName = "config.json"
	tokensFileName = "tokens.json"
)

// ListenConfig defines the loopback listen addresses for agy-pool servers.
type ListenConfig struct {
	CloudCode string `json:"cloud_code"` // default "127.0.0.1:8317"
	AICode    string `json:"aicode"`     // default "127.0.0.1:8318"
	Admin     string `json:"admin"`      // default "127.0.0.1:8319"
}

// OAuthConfig stores the locally extracted or configured OAuth client credentials.
type OAuthConfig struct {
	ClientID     string `json:"client_id"`
	ClientSecret string `json:"client_secret"`
}

// AccountConfig describes a configured account in priority order.
type AccountConfig struct {
	Alias   string `json:"alias"`
	Email   string `json:"email"`
	Enabled bool   `json:"enabled"`
}

// Config holds the persisted agy-pool configuration.
type Config struct {
	Listen    ListenConfig    `json:"listen"`
	AgyBinary string          `json:"agy_binary"` // default "~/.local/bin/agy"
	OAuth     OAuthConfig     `json:"oauth"`
	Accounts  []AccountConfig `json:"accounts"`
}

// Token holds OAuth credentials for a single account.
type Token struct {
	AccessToken  string    `json:"access_token"`
	TokenType    string    `json:"token_type"`
	RefreshToken string    `json:"refresh_token"`
	Expiry       time.Time `json:"expiry"`
}

// Store manages thread-safe in-memory state backed by atomic 0600 JSON files.
//
//     Write / Reload
//       -> acquire ioMu (serializes disk I/O)
//       -> validate & write temp file (0600) -> rename atomically
//       -> acquire mu.Lock() -> swap in-memory snapshot
//
// Locking: ioMu always precedes mu; readers take mu.RLock() without disk I/O.
// Guarantees: directory is 0700, files are 0600, and failed reloads preserve
// the previous in-memory snapshot untouched.
type Store struct {
	ioMu   sync.Mutex
	mu     sync.RWMutex
	dir    string
	config Config
	tokens map[string]Token
}

// New initializes a Store rooted at dir (creating it with 0700 permissions) and loads existing state.
func New(dir string) (*Store, error) {
	if dir == "" {
		return nil, errors.New("store: directory path must not be empty")
	}
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, fmt.Errorf("store: create dir %q: %w", dir, err)
	}
	if err := os.Chmod(dir, 0o700); err != nil {
		return nil, fmt.Errorf("store: chmod dir %q: %w", dir, err)
	}

	s := &Store{
		dir:    dir,
		config: defaultConfig(),
		tokens: make(map[string]Token),
	}
	if err := s.Load(); err != nil {
		return nil, err
	}
	return s, nil
}

// Load reads and validates config.json and tokens.json into memory.
func (s *Store) Load() error {
	return s.Reload()
}

// Reload validates both config.json and tokens.json before swapping in-memory state.
func (s *Store) Reload() error {
	s.ioMu.Lock()
	defer s.ioMu.Unlock()

	cfg, tokens, err := s.readAndValidate()
	if err != nil {
		return err
	}

	s.mu.Lock()
	s.config = cfg
	s.tokens = tokens
	s.mu.Unlock()
	return nil
}

// Config returns a copy of the current in-memory configuration.
func (s *Store) Config() Config {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return cloneConfig(s.config)
}

// SaveConfig normalizes defaults, writes config.json atomically with 0600 permissions, and updates memory.
func (s *Store) SaveConfig(cfg Config) error {
	next := cloneConfig(withDefaults(cfg))
	data, err := marshalJSON(next)
	if err != nil {
		return fmt.Errorf("store: marshal config: %w", err)
	}

	s.ioMu.Lock()
	defer s.ioMu.Unlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	if err := writeAtomic(filepath.Join(s.dir, configFileName), data); err != nil {
		return fmt.Errorf("store: save config: %w", err)
	}
	s.config = next
	return nil
}

// Token returns the stored OAuth token for alias, if present.
func (s *Store) Token(alias string) (Token, bool) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	tok, ok := s.tokens[alias]
	return tok, ok
}

// SaveToken persists tok for alias atomically with 0600 permissions and updates memory.
func (s *Store) SaveToken(alias string, tok Token) error {
	if alias == "" {
		return errors.New("store: alias must not be empty")
	}

	s.ioMu.Lock()
	defer s.ioMu.Unlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	next := maps.Clone(s.tokens)
	if next == nil {
		next = make(map[string]Token)
	}
	next[alias] = tok

	data, err := marshalJSON(next)
	if err != nil {
		return fmt.Errorf("store: marshal tokens: %w", err)
	}
	if err := writeAtomic(filepath.Join(s.dir, tokensFileName), data); err != nil {
		return fmt.Errorf("store: save tokens: %w", err)
	}
	s.tokens = next
	return nil
}

// DeleteAccount removes alias from both Config.Accounts and tokens.json.
func (s *Store) DeleteAccount(alias string) error {
	if alias == "" {
		return errors.New("store: alias must not be empty")
	}

	s.ioMu.Lock()
	defer s.ioMu.Unlock()

	s.mu.Lock()
	defer s.mu.Unlock()

	nextCfg := cloneConfig(s.config)
	filtered := make([]AccountConfig, 0, len(nextCfg.Accounts))
	for _, acct := range nextCfg.Accounts {
		if acct.Alias != alias {
			filtered = append(filtered, acct)
		}
	}
	nextCfg.Accounts = filtered

	nextTokens := maps.Clone(s.tokens)
	if nextTokens == nil {
		nextTokens = make(map[string]Token)
	}
	delete(nextTokens, alias)

	cfgData, err := marshalJSON(nextCfg)
	if err != nil {
		return fmt.Errorf("store: marshal config: %w", err)
	}
	tokData, err := marshalJSON(nextTokens)
	if err != nil {
		return fmt.Errorf("store: marshal tokens: %w", err)
	}

	if err := writeAtomic(filepath.Join(s.dir, configFileName), cfgData); err != nil {
		return fmt.Errorf("store: write config on delete: %w", err)
	}
	s.config = nextCfg

	if err := writeAtomic(filepath.Join(s.dir, tokensFileName), tokData); err != nil {
		return fmt.Errorf("store: write tokens on delete: %w", err)
	}
	s.tokens = nextTokens
	return nil
}

func (s *Store) readAndValidate() (Config, map[string]Token, error) {
	cfg := defaultConfig()
	cfgPath := filepath.Join(s.dir, configFileName)
	if data, err := os.ReadFile(cfgPath); err == nil {
		var parsed Config
		if err := json.Unmarshal(data, &parsed); err != nil {
			return Config{}, nil, fmt.Errorf("store: parse %s: %w", configFileName, err)
		}
		cfg = cloneConfig(withDefaults(parsed))
	} else if !errors.Is(err, os.ErrNotExist) {
		return Config{}, nil, fmt.Errorf("store: read %s: %w", configFileName, err)
	}

	tokens := make(map[string]Token)
	tokPath := filepath.Join(s.dir, tokensFileName)
	if data, err := os.ReadFile(tokPath); err == nil {
		var parsed map[string]Token
		if err := json.Unmarshal(data, &parsed); err != nil {
			return Config{}, nil, fmt.Errorf("store: parse %s: %w", tokensFileName, err)
		}
		if parsed != nil {
			tokens = parsed
		}
	} else if !errors.Is(err, os.ErrNotExist) {
		return Config{}, nil, fmt.Errorf("store: read %s: %w", tokensFileName, err)
	}

	return cfg, tokens, nil
}

func defaultConfig() Config {
	return Config{
		Listen: ListenConfig{
			CloudCode: DefaultCloudCodeListen,
			AICode:    DefaultAICodeListen,
			Admin:     DefaultAdminListen,
		},
		AgyBinary: DefaultAgyBinary,
	}
}

func withDefaults(cfg Config) Config {
	if cfg.Listen.CloudCode == "" {
		cfg.Listen.CloudCode = DefaultCloudCodeListen
	}
	if cfg.Listen.AICode == "" {
		cfg.Listen.AICode = DefaultAICodeListen
	}
	if cfg.Listen.Admin == "" {
		cfg.Listen.Admin = DefaultAdminListen
	}
	if cfg.AgyBinary == "" {
		cfg.AgyBinary = DefaultAgyBinary
	}
	return cfg
}

func cloneConfig(cfg Config) Config {
	cfg.Accounts = slices.Clone(cfg.Accounts)
	return cfg
}

func marshalJSON(v any) ([]byte, error) {
	data, err := json.MarshalIndent(v, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(data, '\n'), nil
}

func writeAtomic(path string, data []byte) error {
	dir := filepath.Dir(path)
	tmp, err := os.CreateTemp(dir, ".tmp-*")
	if err != nil {
		return fmt.Errorf("create temp file: %w", err)
	}
	tmpName := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpName)
		}
	}()

	if err := tmp.Chmod(0o600); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("chmod temp file: %w", err)
	}
	if _, err := tmp.Write(data); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("write temp file: %w", err)
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return fmt.Errorf("sync temp file: %w", err)
	}
	if err := tmp.Close(); err != nil {
		return fmt.Errorf("close temp file: %w", err)
	}
	if err := os.Rename(tmpName, path); err != nil {
		return fmt.Errorf("rename temp file: %w", err)
	}
	cleanup = false
	return nil
}
