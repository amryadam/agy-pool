# `agy-pool` Switch Logging and macOS Menu Bar App Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task.
> Steps use checkbox (`- [ ]`) syntax for tracking.

**Goal:** Add structured switch/event logging, cached per-account quota, and immediate manual account switching to the `agy-pool` Go daemon, plus build the native macOS SwiftUI `AgyPoolBar.app` matching the approved TryJuice monochrome design.

**Architecture:** The Go daemon (`127.0.0.1:8319`) owns all Google API calls, OAuth tokens, quota caching, and a 50-event ring buffer + `logfmt` stdout stream.
`AgyPoolBar.app` is a zero-dependency Swift 6 / SwiftUI `MenuBarExtra` (`.window`, `LSUIElement = true`) that polls `GET /status` over loopback every 15s and sends control actions (`POST /accounts/switch`, `/accounts/toggle`, `/accounts/unsuspend`, `/quota/refresh`, `/reload`) to `127.0.0.1:8319`.

**Tech Stack:** Go 1.24 (stdlib only), Swift 6.0+ / SwiftUI (macOS 14+, `ServiceManagement`, zero third-party packages), GitHub Actions (`ubuntu-latest` + `macos-15`).

**Spec:** [2026-12-06-menubar-and-switch-logs-design.md](../specs/2026-12-06-menubar-and-switch-logs-design.md)

## Contents

- [Global Constraints](#global-constraints)
- [Review Focus](#review-focus)
- [Task 1: Go Structured Event Log and Cached Quota Summary](#task-1-go-structured-event-log-and-cached-quota-summary)
- [Task 2: Go SwitchAll, Event Wiring, Admin Control API, and Background Refresh](#task-2-go-switchall-event-wiring-admin-control-api-and-background-refresh)
- [Task 3: SwiftPM Package, Models, AdminClient, and Unit Tests](#task-3-swiftpm-package-models-adminclient-and-unit-tests)
- [Task 4: SwiftUI MenuBarExtra UI Matching TryJuice Design](#task-4-swiftui-menubarextra-ui-matching-tryjuice-design)
- [Task 5: Bundle Script, CI/Release Workflows, and Verification](#task-5-bundle-script-cirelease-workflows-and-verification)

## Global Constraints

- **Zero external runtime dependencies** in `go.mod` (`go 1.24`) and `macos/AgyPoolBar/Package.swift` (`swift-tools-version: 6.0`, `.macOS(.v14)`).
- **Public-repo hygiene:** zero real emails, tokens, OAuth secrets, or `/Users/<name>` literals anywhere in source or tests (`comment_standards_test.go` must pass).
- **Go comments:** follow `docs/standards.md` (summary-first, <= 68-col ASCII diagrams, no spec/task locators or banned ALL-CAPS words).
- **No hardcoded `agy` version:** cold-start `User-Agent` comes from `<agy_binary> --version` and updates on every proxied request.

## Review Focus

1. **Manual switch clears cooldowns and remaps every active pin:** `POST /accounts/switch` must reject `disabled`/`suspended`/`auth_error` (`409`), clear active cooldowns on the target alias, and assign fresh UUIDv4 tuples to all pins moved from another alias.
2. **Quota refresh throttling:** `POST /quota/refresh` without `?force=true` must return cached data if refreshed within 30s, avoiding Google API spam on rapid popover open/close.
3. **Cold-start `User-Agent`:** background/on-demand quota refreshes must never send `Go-http-client/1.1` when `<agy_binary> --version` is available or after any proxied request.
4. **SwiftUI concurrency safety (Swift 6):** `PoolStore` is `@MainActor @Observable`; `AdminClient` is `Sendable` with non-blocking async/await; polling task cancels cleanly.
5. **Daemon offline resilience:** when `127.0.0.1:8319` is unreachable, `AgyPoolBar` renders the dimmed offline state and banner with a working **Retry** button without crashing or spamming alerts.

---

### Task 1: Go Structured Event Log and Cached Quota Summary

**Files:**
- Create: `internal/events/log.go`
- Test: `internal/events/log_test.go`
- Modify: `internal/quota/client.go`
- Create: `internal/quota/cache.go`
- Test: `internal/quota/client_test.go`

**Interfaces:**
- Produces:

```go
package events

type Event struct {
	Timestamp time.Time `json:"timestamp"`
	Type      string    `json:"type"`                 // failover | cooldown | manual_switch | token_refresh | suspended | unsuspended | toggle
	From      string    `json:"from,omitempty"`
	To        string    `json:"to,omitempty"`
	Alias     string    `json:"alias,omitempty"`
	Group     string    `json:"group,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	ResetTime string    `json:"reset_time,omitempty"`
	PinsMoved int       `json:"pins_moved,omitempty"`
}

type Log struct { /* mutex, writer, ring buffer cap 50, now func */ }

func NewLog(w io.Writer, cap int, now func() time.Time) *Log
func (l *Log) Record(ev Event)
func (l *Log) Recent(limit int) []Event // newest first
```

```go
package quota

type BucketSnapshot struct {
	BucketID          string     `json:"bucket_id"`
	Window            string     `json:"window"`
	RemainingFraction float64    `json:"remaining_fraction"`
	ResetTime         *time.Time `json:"reset_time,omitempty"`
}

type AccountQuota struct {
	FetchedAt time.Time        `json:"fetched_at"`
	Buckets   []BucketSnapshot `json:"buckets"`
}

type Cache struct { /* mutex, map[string]AccountQuota, lastRefresh time.Time */ }

func NewCache() *Cache
func (c *Cache) Set(alias string, q AccountQuota)
func (c *Cache) Get(alias string) (AccountQuota, bool)
func (c *Cache) Snapshot() map[string]AccountQuota
func (c *Cache) LastRefresh() time.Time
func (c *Cache) MarkRefreshed(t time.Time)

// Additions on quota.Client:
func (c *Client) ObserveUserAgent(ua string)
func (c *Client) SetCache(cache *Cache)
func (c *Client) FetchSummary(ctx context.Context, alias, accessToken, userAgent string) (AccountQuota, error)
```

- [ ] **Step 1: Write failing tests in `internal/events/log_test.go` and `internal/quota/client_test.go`**
- [ ] **Step 2: Implement `internal/events/log.go`, `internal/quota/cache.go`, and update `internal/quota/client.go`** (have `LookupResetTime` update `cache` automatically when set)
- [ ] **Step 3: Run `go test -race -count=1 ./internal/events/... ./internal/quota/...`**
- [ ] **Step 4: Commit** (`Events: add structured switch log ring buffer and cached quota summary`)

---

### Task 2: Go `SwitchAll`, Event Wiring, Admin Control API, and Background Refresh

**Files:**
- Modify: `internal/router/router.go`
- Test: `internal/router/router_test.go`
- Modify: `internal/oauth/manager.go`
- Modify: `internal/proxy/proxy.go`
- Modify: `internal/admin/server.go`
- Test: `internal/admin/server_test.go`
- Modify: `cmd/agy-pool/main.go`
- Test: `cmd/agy-pool/main_test.go`

**Interfaces:**
- Consumes: `events.Log`, `quota.Cache`, `quota.Client.FetchSummary`, `quota.Client.ObserveUserAgent`.
- Produces:
  - `router.Router.SwitchAll(alias string) (prevPrimary string, pinsMoved int, err error)` — moves `alias` to index 0, clears active cooldowns on `alias`, re-pins every active pin with `pin.alias != alias` onto `alias` with a fresh UUIDv4 tuple.
  - `oauth.TokenManager.SetEvents(ev *events.Log)` — logs `token_refresh`.
  - `proxy.Config.Events *events.Log` — logs `failover`, `cooldown`, `suspended`; calls `Quota.ObserveUserAgent(ua)` on every proxied request.
  - `admin.NewHandlerWithOptions(admin.Options{Store, Router, Tokens, Quota, Cache, Events})` (keeping `admin.NewHandler` backward-compatible):
    - `GET /status` includes `accounts[].quota` and `events[]` (max 20, newest first).
    - `POST /quota/refresh` (30s throttle unless `?force=true`).
    - `POST /accounts/switch` (`{"alias":"..."}`), `POST /accounts/toggle` (`{"alias":"...","enabled":bool}`), `POST /accounts/unsuspend` (`{"alias":"..."}`).
  - `cmd/agy-pool/main.go`: seeds cold-start `User-Agent` from `<agy_binary> --version`, wires `events.NewLog(deps.stdout, 50, nil)` + `quota.NewCache()`, and runs a 5-minute background quota refresh ticker in `runServe`.

- [ ] **Step 1: Write failing tests for `router.SwitchAll`, admin control routes, quota refresh throttle, and event emission**
- [ ] **Step 2: Implement router, oauth, proxy, admin, and CLI serve wiring**
- [ ] **Step 3: Run `go vet ./... && go test -race -count=1 ./...`** (including `comment_standards_test.go`)
- [ ] **Step 4: Commit** (`Admin: add immediate manual switch, quota refresh, and switch event logging`)

---

### Task 3: SwiftPM Package, Models, `AdminClient`, and Unit Tests

**Files:**
- Create: `macos/AgyPoolBar/Package.swift`
- Create: `macos/AgyPoolBar/Sources/AgyPoolBar/Models/PoolModels.swift`
- Create: `macos/AgyPoolBar/Sources/AgyPoolBar/Services/AdminClient.swift`
- Test: `macos/AgyPoolBar/Tests/AgyPoolBarTests/PoolModelsTests.swift`

**Interfaces:**
- Produces:
  - `StatusResponse`, `AccountStatus`, `AccountQuota`, `BucketSnapshot`, `PoolEvent` (`Codable`, `Sendable`, `Equatable`, `Identifiable`).
  - `MenuBarSummary` helper computing menu bar icon state (`active` / `cooldown` / `alert` / `offline`), label text (`primary 72%`, `primary !`, `agy-pool`), and formatted reset countdowns (`4h 58m`, `2d 1h`, `—`).
  - `AdminClient` (`Sendable` struct over `URLSession`) with `fetchStatus()`, `refreshQuota(force:)`, `switchAccount(alias:)`, `toggleAccount(alias:enabled:)`, `unsuspendAccount(alias:)`, `reloadConfig()`.

- [ ] **Step 1: Create `Package.swift`, `PoolModels.swift`, `AdminClient.swift`, and `PoolModelsTests.swift`**
- [ ] **Step 2: Run `cd macos/AgyPoolBar && swift test`**
- [ ] **Step 3: Commit** (`Menubar: add SwiftPM package, models, and loopback AdminClient`)

---

### Task 4: SwiftUI `MenuBarExtra` UI Matching TryJuice Design

**Files:**
- Create: `macos/AgyPoolBar/Sources/AgyPoolBar/App/PoolStore.swift`
- Create: `macos/AgyPoolBar/Sources/AgyPoolBar/UI/Theme.swift`
- Create: `macos/AgyPoolBar/Sources/AgyPoolBar/UI/SunburstMark.swift`
- Create: `macos/AgyPoolBar/Sources/AgyPoolBar/UI/PopoverView.swift`
- Create: `macos/AgyPoolBar/Sources/AgyPoolBar/UI/PoolTabView.swift`
- Create: `macos/AgyPoolBar/Sources/AgyPoolBar/UI/SwitchesTabView.swift`
- Create: `macos/AgyPoolBar/Sources/AgyPoolBar/UI/DaemonTabView.swift`
- Create: `macos/AgyPoolBar/Sources/AgyPoolBar/AgyPoolBarApp.swift`

**Interfaces:**
- Consumes: `PoolModels`, `AdminClient`.
- Produces: complete native macOS `MenuBarExtra(.window)` app matching the TryJuice monochrome dark/light design (top bar + status pill + Refresh + Appearance toggle, 3-tab bottom bar `Pool | Switches | Daemon`, dynamic alert banner, inverted dark Active Primary Hero Card with 28pt hero % + 4 meters, compact Backup Pool rows with Switch + context menu, terminal-style Switches log tab + Open Logs, Daemon tab with Reload Config / Open Config Folder / Launch at Login via `SMAppService.mainApp` / Switch Appearance / Quit Bar, and toast feedback pill).

- [ ] **Step 1: Implement `PoolStore.swift`, `Theme.swift`, `SunburstMark.swift`, and the 4 UI views + `AgyPoolBarApp.swift`**
- [ ] **Step 2: Run `cd macos/AgyPoolBar && swift build && swift test`**
- [ ] **Step 3: Commit** (`Menubar: add SwiftUI MenuBarExtra UI matching monochrome TryJuice design`)

---

### Task 5: Bundle Script, CI/Release Workflows, and Full Verification

**Files:**
- Create: `macos/AgyPoolBar/scripts/bundle-app.sh`
- Modify: `.github/workflows/ci.yml`
- Modify: `.github/workflows/release.yml`
- Modify: `README.md`

- [ ] **Step 1: Create `macos/AgyPoolBar/scripts/bundle-app.sh`** (builds release binary, writes `Info.plist` with `LSUIElement = true` and `com.agypool.menubar`, ad-hoc signs with `codesign --force --sign -`)
- [ ] **Step 2: Add `macos-15` Swift test job to `.github/workflows/ci.yml` and `AgyPoolBar_<tag>_darwin_arm64.zip` release job to `.github/workflows/release.yml`; document `AgyPoolBar` in `README.md`**
- [ ] **Step 3: Verify `go vet ./...`, `go test -race -count=1 ./...`, `cd macos/AgyPoolBar && swift test && ./scripts/bundle-app.sh /tmp/AgyPoolBar-check.app && rm -rf /tmp/AgyPoolBar-check.app`**
- [ ] **Step 4: Commit** (`Ci: add AgyPoolBar app bundler and macOS CI/release workflows`)
