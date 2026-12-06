# `agy-pool` Switch Logging and macOS Menu Bar App Design

## Contents

- [Intent and Why](#intent-and-why)
- [Goals, Non-Goals, and Anti-Goals](#goals-non-goals-and-anti-goals)
- [Constraints](#constraints)
- [Approaches Considered](#approaches-considered)
- [System Architecture](#system-architecture)
- [Daemon Enhancements (Go)](#daemon-enhancements-go)
  - [Structured Event Logging and Ring Buffer](#structured-event-logging-and-ring-buffer)
  - [Cached Per-Account Quota Summary](#cached-per-account-quota-summary)
  - [Immediate Manual Switch and Account Control API](#immediate-manual-switch-and-account-control-api)
- [macOS Menu Bar App (`AgyPoolBar`)](#macos-menu-bar-app-agypoolbar)
  - [Menu Bar Label and Popover Layout](#menu-bar-label-and-popover-layout)
  - [Refresh Cadence and User Actions](#refresh-cadence-and-user-actions)
  - [Packaging, Auto-Launch, and CI/Release](#packaging-auto-launch-and-cirelease)
- [Designer Calls to Confirm](#designer-calls-to-confirm)
- [Left to the Builder](#left-to-the-builder)

## Intent and Why

`agy-pool` currently runs silently in the background with no log lines when failovers happen and no visual glance at remaining quota across pooled accounts.
This feature adds structured switch/event logging to the `agy-pool` daemon and a lightweight native macOS menu bar app (`AgyPoolBar.app`) so the user can see every account's Gemini and Claude/GPT quota bars, inspect recent switches, and manually switch all active and new conversations to another account in one click without restarting `agy`.

## Goals, Non-Goals, and Anti-Goals

### Goals

- Emit structured, single-line log entries to stdout (captured in `~/Library/Logs/agy-pool/agy-pool.stdout.log`) for every failover, manual switch, cooldown entry, token refresh, and `403 TOS_VIOLATION` quarantine.
- Keep an in-memory ring buffer of recent events exposed over `127.0.0.1:8319` so the menu bar app displays recent switches without parsing log files.
- Cache per-account quota (`gemini-5h`, `gemini-weekly`, `3p-5h`, `3p-weekly`) inside the Go daemon and expose it via `127.0.0.1:8319`.
- Support immediate manual switching from the menu bar: promote the chosen account to priority #1, persist the new order to `config.json`, and immediately re-pin all active conversations onto it with fresh UUIDv4 IDs.
- Support enabling/disabling accounts, clearing `403 TOS_VIOLATION` suspensions, and refreshing quota on demand from the menu bar.
- Build `AgyPoolBar.app` automatically in GitHub Actions on macOS runners alongside the Go release artifacts.

### Non-Goals

- Adding OAuth login or Keychain capture inside the Swift UI (remains in `agy-pool accounts capture <alias>`).
- Supporting Windows or Linux tray icons.
- Running a separate quota poller inside the Swift app (all Google API calls stay inside the Go daemon).

### Anti-Goals

- **Duplicating token/OAuth logic in Swift:** `AgyPoolBar` must never read `~/.config/agy-pool/tokens.json` or call Google directly.
- **Polling Google aggressively while idle:** quota refreshes happen on popover open (with a short cache TTL), after a `429`, or on a gentle background interval.
- **Reusing `cascade_id` across accounts on manual switch:** immediate manual cutover must assign fresh UUIDv4 `(cascade_id', trajectory_id', sessionId')` tuples to every re-pinned conversation, matching automatic `429` failover.

## Constraints

- **Go daemon:** zero external runtime dependencies in `go.mod` (`go 1.24`), loopback-only admin API (`127.0.0.1:8319`), `docs/standards.md` comment rules and `comment_standards_test.go` must remain green.
- **Swift app:** Swift 6.0+ SwiftPM package (`macos/AgyPoolBar/`), targeting macOS 14+ (`@Observable`, `MenuBarExtra(.window)`), zero third-party Swift package dependencies, `LSUIElement = true` (no Dock icon).
- **Public repository hygiene:** zero personal emails, tokens, OAuth credentials, or `/Users/<name>` paths anywhere in source or tests.

## Approaches Considered

| Approach | Summary | Tradeoffs | Decision |
|---|---|---|---|
| **1. Native Swift / SwiftUI (`MenuBarExtra`) via SwiftPM** | Standalone SwiftUI app under `macos/AgyPoolBar/` packaged as `AgyPoolBar.app`, talking to `127.0.0.1:8319`. | ~15 MB RAM, crisp native quota bars and popover, builds via `swift build` on macOS CI runners, keeps Go daemon `CGO_ENABLED=0`. macOS-only. | **Selected** |
| **2. Go `systray` (CGo `NSMenu`)** | Text-only macOS menu compiled into the Go binary. | Single binary, but cannot render visual quota bars/cards and requires `CGO_ENABLED=1` (breaking static cross-compilation). | Rejected |
| **3. Tauri / Electron** | Web-based menu bar popover. | ~150+ MB RAM or extra Rust/Node toolchain overhead for a simple local popover. | Rejected |

## System Architecture

```text
  AgyPoolBar.app (SwiftUI MenuBarExtra, LSUIElement=true)
        │  HTTP JSON (loopback only: 127.0.0.1:8319)
        ▼
  agy-pool daemon (Go, launchd)
    ├─ GET  /healthz                  # liveness
    ├─ GET  /status                   # accounts, pins, cooldowns, cached quota, recent events
    ├─ POST /quota/refresh            # force-refresh quota summary for all enabled accounts
    ├─ POST /accounts/switch          # promote alias to #1 + re-pin all active convs with fresh UUIDv4s
    ├─ POST /accounts/toggle          # enable or disable an account (persisted to config.json)
    ├─ POST /accounts/unsuspend       # clear 403 TOS_VIOLATION suspension for an account
    └─ POST /reload                   # reload config.json and tokens.json
```

## Daemon Enhancements (Go)

### Structured Event Logging and Ring Buffer

- Introduce a lightweight thread-safe `events.Log` (`internal/events/log.go`) that writes one human-readable `logfmt`-style line to `io.Writer` (`os.Stdout` in `serve`) and retains the last 50 events in a ring buffer.
- Event types emitted:

```text
ts=2026-12-06T11:58:32Z event=failover     from=primary to=backup group=gemini reason=429 reset=2026-12-06T11:58:32Z pins_moved=1
ts=2026-12-06T11:59:10Z event=cooldown     alias=backup group=gemini reason=429 reset=2026-12-06T12:13:14Z
ts=2026-12-06T12:01:05Z event=manual_switch from=primary to=backup pins_moved=3
ts=2026-12-06T12:05:10Z event=token_refresh alias=backup expiry=2026-12-06T13:05:10Z
ts=2026-12-06T12:10:00Z event=suspended    alias=backup reason=403_TOS_VIOLATION
ts=2026-12-06T12:15:00Z event=unsuspended  alias=backup
ts=2026-12-06T12:16:00Z event=toggle       alias=backup enabled=false
```

- Every event object serialized in `GET /status` (`events[]`, newest first, capped at 20):

```json
{
  "timestamp": "2026-12-06T11:58:32Z", // RFC3339 UTC
  "type": "failover",                  // failover | cooldown | manual_switch | token_refresh | suspended | unsuspended | toggle
  "from": "primary",                   // optional source alias
  "to": "backup",                      // optional target alias
  "alias": "backup",                   // optional single-account alias
  "group": "gemini",                   // optional model group ("gemini" | "3p")
  "reason": "429",                     // short machine reason
  "reset_time": "2026-12-06T11:58:32Z",// optional RFC3339 cooldown reset
  "pins_moved": 1                      // optional count of conversations re-pinned
}
```

### Cached Per-Account Quota Summary

- Extend `internal/quota` with `FetchSummary(ctx, alias, accessToken, userAgent)` returning structured bucket snapshots (`gemini-5h`, `gemini-weekly`, `3p-5h`, `3p-weekly` with `remaining_fraction` and optional `reset_time`) alongside the existing `LookupResetTime` (which updates the same cache whenever a `429` occurs!).
- **Cold-start `User-Agent`:** `internal/proxy` records the incoming `User-Agent` on every proxied request via `quota.Client.ObserveUserAgent(ua)`, and on daemon startup `serve` seeds the initial `User-Agent` dynamically from `<agy_binary> --version` (`antigravity/cli/<ver> (<goos>; <goarch>; auth_method=consumer)`), so `Go-http-client/1.1` is never sent to Google and zero versions are hardcoded.
- Add a lightweight `quota.Cache` (mutex-protected map keyed by alias, storing `fetched_at` + buckets):
  - `GET /status` includes cached quota per account without blocking on Google.
  - `POST /quota/refresh` refreshes all enabled, non-suspended accounts in parallel (respecting a 30-second minimum cooldown unless `?force=true` is passed) and returns the updated `StatusResponse`.
  - Background refresh ticker in `serve`: gentle 5-minute interval only while accounts are configured (skips suspended/disabled accounts), plus automatic cache update whenever a `429` lookup runs.
- Response addition per account in `GET /status`:

```json
{
  "alias": "primary",
  "email": "user@example.com",
  "enabled": true,
  "suspended": false,
  "auth_error": false,
  "cooldowns": { "gemini": "2026-12-06T11:58:32Z" },
  "quota": {
    "fetched_at": "2026-12-06T11:55:00Z",
    "buckets": [
      { "bucket_id": "gemini-5h", "window": "5h", "remaining_fraction": 0.72, "reset_time": "2026-12-06T12:13:14Z" },
      { "bucket_id": "gemini-weekly", "window": "weekly", "remaining_fraction": 0.92, "reset_time": "2026-12-13T07:13:14Z" },
      { "bucket_id": "3p-5h", "window": "5h", "remaining_fraction": 1.0 },
      { "bucket_id": "3p-weekly", "window": "weekly", "remaining_fraction": 0.06, "reset_time": "2026-12-07T11:51:38Z" }
    ]
  }
}
```

### Immediate Manual Switch and Account Control API

All mutation endpoints on `127.0.0.1:8319` are serialized by `reloadMu` and return the updated `StatusResponse` (`200 OK`):

```http
POST /accounts/switch
Content-Type: application/json

{"alias": "backup"}
```

Behavior of `POST /accounts/switch`:
1. Validate `alias` exists, is enabled, is not suspended, and does not have `auth_error` (`400`/`409` otherwise).
2. Reorder `config.json` so `alias` is index `0` (preserving relative order of remaining accounts) and persist atomically via `store.SaveConfig`.
3. Call `router.SwitchAll(alias)`: updates account priority order, clears any active cooldowns on `alias` (so the user's explicit switch does not immediately bounce back; if the account is still exhausted, the next `429` re-establishes the exact `resetTime`), and for every currently active pin whose `pin.alias != alias`, moves `pin.alias = alias` and generates a fresh UUIDv4 tuple `(CascadeID, TrajectoryID, SessionID)` so no `cascade_id` is shared with the previous account.
4. Emit a `manual_switch` event with `from`, `to`, and `pins_moved`.

```http
POST /accounts/toggle
Content-Type: application/json

{"alias": "backup", "enabled": false}
```

```http
POST /accounts/unsuspend
Content-Type: application/json

{"alias": "backup"}
```

- `POST /accounts/toggle` persists `enabled` to `config.json`, calls `router.UpdateAccounts`, and logs a `toggle` event.
- `POST /accounts/unsuspend` calls `router.ClearSuspended(alias)` and logs an `unsuspended` event.

## macOS Menu Bar App (`AgyPoolBar`)

### Menu Bar Label and Popover Layout

- **Menu bar item (`MenuBarExtra`, `.window` style):**
  - Displays a compact status indicator: SF Symbol + active primary alias + `gemini 5h` % (for example `● primary 72%`), using an amber indicator if the primary is in cooldown, a red badge if any account is `suspended` or `auth_error`, and dimmed if the daemon is offline.
- **Visual design system (monochrome dark/light, matching the approved TryJuice design):**
  - Fixed ~390pt wide popover with pitch-black (`#000000`) ground and `#111111` cards in Dark mode (`#F1F1F1` ground and `#FFFFFF` cards in Light mode), hairline borders (`#242424` / `#E2E2E2`), tabular numerals, and semantic status colors (`#4ADE80` green, `#D9770F` amber, `#DC2626` red).
  - **Top bar:** sunburst mark + `AgyPoolBar` + live status pill (`● 3 pins` / `● cooldown` / `● 403 alert` / `● offline`) + Refresh (`↻`) and Appearance (`Dark`/`Light`) icon buttons.
  - **3-Tab bottom bar (`Pool` | `Switches` | `Daemon`):**
    1. **Pool tab:**
       - Dynamic alert banner when needed (amber cooldown with `Switch`, red `403 TOS_VIOLATION` with `Clear`, muted offline with `Retry`).
       - **Active Primary Hero Card** (inverted dark `#101010`/`#111111` surface in both themes, check disc, alias + email, large 28pt hero `gemini 5h` %, and 4 full 6pt quota meters: `Gemini 5h`, `Gemini weekly`, `Claude/GPT 5h`, `Claude/GPT wk` with `pct% · reset` monospace values).
       - **Backup Pool** section (`Backup Pool` + `N ready`) with compact account rows (status dot, alias, `pct% gemini 5h · reset` or red `403 TOS_VIOLATION`, one-click **Switch** button, and context menu for Enable/Disable or Clear Suspension).
    2. **Switches tab:**
       - Terminal-styled event log box (`agy-pool.stdout.log` / `127.0.0.1:8319` header) showing green `[HH:MM:SS]` monospace timestamps and recent switch/failover/refresh/quarantine events, plus an **Open Logs** action.
    3. **Daemon tab:**
       - Status group (`Daemon: Online/Offline`, `Endpoint: 127.0.0.1:8319`, `Appearance: Dark/Light`) and action rows (**Reload Config**, **Open Config Folder**, **Launch at Login** via `SMAppService.mainApp`, **Switch Appearance**, **Quit Bar**).
  - Bottom toast pill confirming actions (`Switched to Backup · 3 pins`, `Quota refreshed`, `Quarantine cleared`, `Config reloaded`).

### Refresh Cadence and User Actions

- When the popover opens, `AgyPoolBar` fetches `GET /status` immediately and triggers `POST /quota/refresh` (which is rate-limited to 30s on the daemon side unless the user clicks the manual `↻` button with `?force=true`).
- While closed, `AgyPoolBar` polls `GET /status` every 15 seconds (pure loopback in-memory read — zero Google API calls) to keep the menu bar label fresh and detect daemon offline/suspension changes.

### Packaging, Auto-Launch, and CI/Release

- Source lives in `macos/AgyPoolBar/` (`Package.swift`, `Sources/AgyPoolBar/...`, `Tests/AgyPoolBarTests/...`).
- Include a build/bundle script `macos/AgyPoolBar/scripts/bundle-app.sh` that runs `swift build -c release`, assembles `AgyPoolBar.app` with `Info.plist` (`LSUIElement = true`, bundle ID `com.agypool.menubar`), and ad-hoc signs it (`codesign --force --sign -`).
- Extend `.github/workflows/ci.yml` with a `macos-15` job running `swift test` in `macos/AgyPoolBar`.
- Extend `.github/workflows/release.yml` with a `macos-15` job building `AgyPoolBar_<tag>_darwin_arm64.zip` and attaching it to the GitHub Release alongside the Go tarballs.

## Designer Calls to Confirm

1. **In-memory 50-event ring buffer + `logfmt` stdout lines** (no separate log-file parsing or SQLite DB).
2. **30-second minimum throttle on `POST /quota/refresh`** (bypassed by manual `?force=true` click) + gentle 5-minute background refresh in the Go daemon.
3. **15-second loopback `GET /status` poll in `AgyPoolBar`** (zero Google API calls while popover is closed).
4. **SwiftPM `macos/AgyPoolBar` targeting macOS 14+** with zero third-party Swift dependencies and ad-hoc signing.
5. **Cold-start `User-Agent` seeded from `<agy_binary> --version`** (and updated on every proxied request) so background/on-demand quota refreshes never send `Go-http-client/1.1` and never hardcode an `agy` version.
6. **Explicit manual switch clears active cooldowns on the target account** (while rejecting `disabled`, `suspended`, or `auth_error` with `409 Conflict`) so an intentional user switch never immediately bounces back.
7. **Header `[⚙]` menu** provides **Reload Config**, **Open Config Folder**, and **Launch at Login** (`SMAppService.mainApp`).

## Left to the Builder

- Exact Go package/file decomposition for `internal/events`, `internal/quota/cache.go`, `router.SwitchAll`, and `internal/admin` routes.
- Exact SwiftUI view decomposition (`AppModel`, `AdminClient`, `PopoverView`, `AccountCardView`, `QuotaBarView`) following `swiftui-expert-skill` and `write-swift` best practices.
- Optional LaunchAgent or `/Applications/AgyPoolBar.app` install helper (`agy-pool service install-bar` or shell script).
