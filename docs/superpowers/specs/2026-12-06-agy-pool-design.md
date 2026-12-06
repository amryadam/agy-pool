# `agy-pool` Design Document

## Contents

- [Intent and Why](#intent-and-why)
- [Goals, Non-Goals, and Anti-Goals](#goals-non-goals-and-anti-goals)
- [Constraints](#constraints)
- [Approaches Considered](#approaches-considered)
- [System Architecture](#system-architecture)
- [Core Behavior](#core-behavior)
  - [Account Pool and Credential Store](#account-pool-and-credential-store)
  - [OAuth Token Refresh and Login](#oauth-token-refresh-and-login)
  - [Routing, Stickiness, and Failover](#routing-stickiness-and-failover)
  - [Wrapper Shim and Lifecycle](#wrapper-shim-and-lifecycle)
- [CLI and Local Status Interface](#cli-and-local-status-interface)
- [Public Repository and Automatic Builds](#public-repository-and-automatic-builds)
- [Designer Calls to Confirm](#designer-calls-to-confirm)
- [Left to the Builder](#left-to-the-builder)

## Intent and Why

`agy-pool` is a local account-pool reverse proxy for the Antigravity terminal CLI (`agy`).
It lets a user with multiple paid Google AI Pro subscriptions pool quota across accounts without ever restarting running interactive `agy` sessions or unattended `agy -p` automation jobs.
Existing switchers such as [AgySwitch](https://github.com/wanghao-SunSky/AgySwitch) swap the active macOS Keychain login and send `SIGTERM` to reload running `agy` processes, which interrupts active conversations and kills automated jobs.
By sitting on loopback HTTP in front of `agy`'s upstream Google endpoints, `agy-pool` swaps `Authorization: Bearer` tokens transparently while `agy` keeps running undisturbed.

## Goals, Non-Goals, and Anti-Goals

### Goals

- Pool multiple personal Google AI Pro accounts behind a local proxy for `agy` without restarting any `agy` process.
- Keep each conversation pinned to a single account (keyed by `cascade_id`) until that account hits its quota limit for the requested model group.
- Fail over transparently on `429` / `RESOURCE_EXHAUSTED` before any SSE tokens stream to `agy`, so `agy` never sees the error.
- Own its own account store and refresh OAuth access tokens independently of AgySwitch.
- Support both interactive `agy` sessions and automated `agy -p` jobs via a `PATH` wrapper shim.
- Run reliably in the background via a macOS `launchd` LaunchAgent.
- Publish cleanly as a public GitHub repository with automated CI tests and release builds.

### Non-Goals

- Supporting `agy acp` flags or non-`agy` clients such as Gemini CLI.
- Providing a GUI, menu-bar app, or web dashboard.
- Sharing or syncing accounts across multiple machines.
- Spoofing or rewriting `User-Agent`, `project`, or conversation `contents` (only `Authorization: Bearer` is replaced on every request, and `request.labels` conversation IDs are remapped on failover).

### Anti-Goals

- **Spreading one conversation across accounts:** never rotate accounts per request while the pinned account still has quota.
- **Restarting or killing `agy`:** never send signals to `agy` processes.
- **Hardcoding secrets in the repository:** never commit Google OAuth client IDs, client secrets, tokens, personal emails, or local absolute user paths.
- **Breaking `agy` when the proxy is stopped:** if the proxy is not listening, the `agy` wrapper must fall back directly to Google rather than failing closed.

## Constraints

- **Upstream endpoints:** `agy` honors two environment variables over plain HTTP with no TLS MITM or custom CA certificate required:

```shell
CLOUD_CODE_URL=http://127.0.0.1:8317       # upstream: https://daily-cloudcode-pa.googleapis.com
AICODE_ENDPOINT_URL=http://127.0.0.1:8318  # upstream: https://aicode.googleapis.com
```

- **Account identity:** upstream requests identify the personal account solely via `Authorization: Bearer <access_token>` (`project` is constant `aicode-consumers` and `User-Agent` is identical across personal accounts).
- **Two independent quota groups per account:** `POST /v1internal:retrieveUserQuotaSummary` returns separate `5h` and `weekly` buckets for:
  - `gemini` (`gemini-5h`, `gemini-weekly`) — Gemini models.
  - `3p` (`3p-5h`, `3p-weekly`) — Claude and GPT models.
  - Untouched buckets (`remainingFraction: 1`) omit `resetTime`.
- **OAuth credentials:** `/Users/<user>/.local/bin/agy` embeds multiple OAuth client IDs and 35-character `GOCSPX-` secrets packed contiguously in the Go binary; only one pair is valid for consumer `agy` refresh tokens.
  Because this is a public repository, `agy-pool` must never embed OAuth client credentials in source code; it extracts and validates the working pair from the user's installed `agy` binary (or accepts explicit local config) and caches it in a `0600` local file.
- **Accepted risk:** pooling personal entitlements may violate Google's Antigravity terms of service and carries a risk of `403 TOS_VIOLATION` suspension.
  Per-conversation stickiness and fill-first routing minimize multi-account concurrency signals.

## Approaches Considered

| Approach | Summary | Tradeoffs | Decision |
|---|---|---|---|
| **1. Standalone Go binary + `launchd`** | Single compiled Go binary (`agy-pool`) using stdlib `net/http` and `httputil.ReverseProxy`, run as a user LaunchAgent. | Zero runtime dependencies, ~10–15 MB RAM idle, native HTTP/2 and SSE flushing, trivial concurrency, survives Homebrew/OS upgrades. | **Selected** |
| **2. Async Python (`uv` + `aiohttp`) + `launchd`** | Python package managed by `uv` with an async reverse proxy and CLI. | Easy to inspect without compiling, but ~50–80 MB RAM idle, coupled to Python/venv upgrades, and fussier pre-header SSE retry buffering. | Rejected |
| **3. Java (Spring Boot / JDK `HttpClient`) + `launchd`** | Fat JAR managed by `launchd`. | Familiar JVM stack, but ~150–300 MB RAM idle and heavier startup/packaging for a loopback utility. | Rejected |
| **4. Forking [CLIProxyAPI](https://github.com/router-for-me/CLIProxyAPI)** | Reusing mainline CLIProxyAPI or [PR #7713](https://github.com/router-for-me/CLIProxyAPI/pull/7713). | Mainline has no Cloud Code route for `agy` and uses a deprecated OAuth client ID (`UNSUPPORTED_CLIENT`); PR #7713 only targets `agy acp`, has no `cascade_id` stickiness, and no quota failover. | Rejected |

## System Architecture

```text
  interactive agy / agy -p
             │
             ▼
   ~/.local/bin/agy-pool-shim  (earlier in PATH as `agy`)
     ├─ if 127.0.0.1:8317 healthy: set CLOUD_CODE_URL + AICODE_ENDPOINT_URL
     └─ else: unset both (fail-open direct to Google)
             │
             ▼
     real `agy` binary
        ├── http://127.0.0.1:8317 ──▶ agy-pool (Cloud Code proxy) ──▶ https://daily-cloudcode-pa.googleapis.com
        └── http://127.0.0.1:8318 ──▶ agy-pool (AICode proxy)     ──▶ https://aicode.googleapis.com
                                           │
                                           ├── Router (fill-first + cascade_id pin + per-group cooldown)
                                           ├── TokenManager (auto-refresh via oauth2.googleapis.com/token)
                                           ├── Store (~/.config/agy-pool/, dir 0700, files 0600)
                                           └── Admin API (127.0.0.1:8319, read-only status + reload)
```

## Core Behavior

### Account Pool and Credential Store

- All state lives under `~/.config/agy-pool/` (directory `0700`, files `0600`) to avoid macOS Keychain ACL prompts across binary rebuilds:

```json
{
  "listen": {
    "cloud_code": "127.0.0.1:8317",
    "aicode": "127.0.0.1:8318",
    "admin": "127.0.0.1:8319"
  },
  "agy_binary": "~/.local/bin/agy",
  "oauth": {
    "client_id": "<extracted-locally>",
    "client_secret": "<extracted-locally>"
  },
  "accounts": [
    {
      "alias": "primary",
      "email": "user@example.com",
      "enabled": true
    }
  ]
}
```

- Account tokens are stored in `~/.config/agy-pool/tokens.json` (`0600`), keyed by alias, holding `access_token`, `refresh_token`, `expiry` (RFC3339), and `token_type`.
- Writes to both `config.json` and `tokens.json` are atomic (write temp file with `0600`, `fsync`, rename) and protected by an in-process mutex.
- Account priority order is the order of the `accounts` array in `config.json`.
- **Adding accounts:**
  - `agy-pool accounts capture <alias>`: imports the currently signed-in `agy` account from macOS Keychain service `gemini`, account `antigravity` (`go-keyring-base64:` payload format), so users sign in with `agy` and capture it — guaranteeing identical OAuth client, scopes, and PKCE flow to `agy` itself.

Keychain entry payload (`gemini`/`antigravity`) is the string `go-keyring-base64:` followed by base64-encoded JSON:

```json
{
  "token": {
    "access_token": "...",            // OAuth2 bearer access token
    "token_type": "Bearer",           // token type
    "refresh_token": "...",           // OAuth2 refresh token
    "expiry": "2026-12-06T11:00:00Z", // RFC3339 expiry timestamp
    "expires_in": 3599                // seconds
  },
  "auth_method": "consumer",          // consumer account marker
  "id_token_email": "user@example.com"// email address
}
```

### OAuth Token Refresh

- On first import or capture (or when `oauth` credentials are missing or rejected with `invalid_client`), `agy-pool` scans the configured `agy` binary for `*.apps.googleusercontent.com` client IDs and 35-character `GOCSPX-` secrets, tests pairs against `https://oauth2.googleapis.com/token` (`grant_type=refresh_token`) using an imported refresh token, and caches the working pair in `config.json`.
- Consumer `agy` tokens carry the standard Google OAuth scopes (`openid`, `userinfo.email`, `userinfo.profile`, `cloud-platform`, `aicode`, `cclog`, `experimentsandconfigs`).
- Before attaching `Authorization: Bearer` to an upstream request, `TokenManager` checks token expiry with a 5-minute safety margin.
- Concurrent requests for the same account coalesce onto a single in-flight refresh (singleflight) so Google never receives duplicate refresh calls.
- If Google returns a new `refresh_token` in the refresh response, `TokenManager` persists it immediately; if refresh fails with `invalid_grant`, the account is marked `auth_error` (skipped by the router and surfaced in `agy-pool status`).

### Routing, Stickiness, and Failover

- **Transport protocol:** both `127.0.0.1:8317` (`daily-cloudcode-pa.googleapis.com`) and `127.0.0.1:8318` (`aicode.googleapis.com`) carry plain HTTP/1.1 JSON (and SSE on `streamGenerateContent`); `h2c` / gRPC trailer proxying is not required.
  - `aicode.googleapis.com` receives `GET /v1alpha:fetchConfig` and `GET /v1alpha:fetchLicenses`; both are unlabeled and route to the current active fill-first account.
  - `v1internal:writeTrajectoryAcls` hits `daily-cloudcode-pa.googleapis.com` once before a conversation's first turn; spike testing confirmed mid-conversation failover succeeds on another account without re-sending `writeTrajectoryAcls`.
- **Model-group classification:** for `POST /v1internal:streamGenerateContent`, inspect the JSON body's `model` field:
  - Models containing `claude` or `gpt` map to group `3p`.
  - All other models (including `gemini`) map to group `gemini`.
- **Conversation key:** extract `request.labels.cascade_id` from `v1internal:streamGenerateContent`.
  - Unlabeled requests (such as pre-turn `streamGenerateContent` calls with empty `cascade_id`, or account-level calls like `loadCodeAssist`, `fetchAvailableModels`, `fetchConfig`, `fetchLicenses`) route to the current active fill-first account without creating an empty pin entry.
- **Fill-first selection:**
  1. If `cascade_id` is pinned to an account `A` and `(A, model_group)` is not in cooldown and `A` is enabled/healthy, use `A`.
  2. Otherwise, pick the first enabled, healthy account in priority order whose `(account, model_group)` is not in cooldown, and pin `cascade_id` to it.
  3. If every enabled account is in cooldown for `model_group`, pass the request through to the account with the earliest `cooldown_until` (or return the last upstream `429` directly to `agy`).
- **Reactive `429` failover:**
  - Buffer request bodies up to 64 MB so any upstream request (`streamGenerateContent` as well as non-streaming Cloud Code / AICode calls) can be transparently replayed on failover before response headers are committed to `agy`.
  - For SSE responses (`streamGenerateContent`), peek the first non-comment SSE `data:` line before writing `200 OK` headers to `agy` so both HTTP `429` and `200 OK` stream-embedded `RESOURCE_EXHAUSTED` errors trigger failover cleanly.
  - When `429` or `RESOURCE_EXHAUSTED` is detected:
    1. Query `retrieveUserQuotaSummary` once on the failed account:

```http
POST https://daily-cloudcode-pa.googleapis.com/v1internal:retrieveUserQuotaSummary HTTP/1.1
Authorization: Bearer <access_token>
Content-Type: application/json
User-Agent: <copied from triggering agy request>

{}
```

    Response shape:

```json
{
  "groups": [
    {
      "buckets": [
        {
          "bucketId": "gemini-weekly",           // or gemini-5h, 3p-weekly, 3p-5h
          "window": "weekly",                    // "weekly" or "5h"
          "resetTime": "2026-12-13T07:13:14Z",   // RFC3339; omitted when remainingFraction == 1
          "remainingFraction": 0.0               // 0.0..1.0
        }
      ]
    }
  ]
}
```

    2. Find the bucket in the matching group (`gemini-*` or `3p-*`) with `remainingFraction <= 0.01` and set `(account, model_group)` cooldown until its `resetTime` (falling back to a 5-minute default cooldown if `resetTime` is omitted or the lookup fails).
    3. Re-pin `cascade_id` to the next available account, generate a fresh UUIDv4 tuple `(cascade_id', trajectory_id', sessionId')` bound to `(original_cascade_id, new_account)`, rewrite those fields in `request.labels` (and the `x-aicode-trajectory-id` header if present) on this retry and every subsequent turn for that conversation on the new account, and transparently retry the request.
       On the initial account, `agy`'s original IDs pass through untouched; remapping happens only after failover so no conversation ID is ever shared between two accounts.
    4. Once healthy `200 OK` headers (and first SSE frame, for streaming) arrive, stream chunks directly to `agy` with immediate flushing.
  - If a `401` is returned upstream, trigger one forced token refresh on that account and retry once before treating it as an auth error.
  - If a `403` containing `TOS_VIOLATION` is returned upstream, immediately quarantine that account as `suspended` (never routed to again unless explicitly re-enabled by the user, surfaced in `agy-pool status`) and forward the `403` directly to `agy` without auto-failing over (**fail loud**, so the user notices immediately before risking other accounts).
  - If all accounts return `429`, forward the final `429` response unmodified to `agy`.
- **Pin eviction:** conversation pins are kept in memory with a TTL (e.g. 24 hours since last use) to bound memory growth over months of uptime.

### Wrapper Shim and Lifecycle

- **Wrapper shim:** a tiny POSIX shell script installed at a user `PATH` directory ahead of `~/.local/bin` (e.g. `~/.local/share/agy-pool/bin/agy`, added to `PATH` before `~/.local/bin`):

```shell
#!/bin/sh
# Fail-open wrapper: route through agy-pool when healthy, otherwise direct to Google.
if curl -sf --max-time 0.2 http://127.0.0.1:8319/healthz >/dev/null 2>&1; then
  export CLOUD_CODE_URL="http://127.0.0.1:8317"
  export AICODE_ENDPOINT_URL="http://127.0.0.1:8318"
else
  unset CLOUD_CODE_URL AICODE_ENDPOINT_URL
fi
exec "${AGY_POOL_REAL_AGY:-$HOME/.local/bin/agy}" "$@"
```

- **`launchd` LaunchAgent:** `agy-pool service install` writes `~/Library/LaunchAgents/com.agypool.daemon.plist` with `RunAtLoad = true`, `KeepAlive = true`, and logs under `~/Library/Logs/agy-pool/`, then loads it via `launchctl bootstrap gui/$(id -u)`.

## CLI and Local Status Interface

```shell
agy-pool serve                               # Run both proxies and local admin API (used by launchd)
agy-pool status                              # Show daemon health, accounts in priority order, cooldowns, active pins
agy-pool accounts capture <alias>            # Capture currently signed-in agy account from macOS Keychain
agy-pool accounts list                       # List configured accounts and auth status
agy-pool accounts order <a1> <a2> ...        # Set fill-first priority order
agy-pool accounts enable|disable <alias>     # Temporarily exclude or re-include an account
agy-pool accounts remove <alias>             # Remove account and its stored tokens
agy-pool service install|uninstall|restart   # Manage launchd LaunchAgent and wrapper shim
```

Local admin endpoints on `127.0.0.1:8319`:

```http
GET /healthz          # 200 OK when proxy listeners are bound (used by wrapper shim)
GET /status           # JSON snapshot of accounts, token expiry, per-group cooldowns, pin counts
POST /reload          # Reload config.json and tokens.json without dropping active SSE streams
```

## Public Repository and Automatic Builds

- **Repository:** public GitHub repository (`agy-pool`), local path `~/Github/agy-pool`.
- **GitHub Actions CI (`.github/workflows/ci.yml`):** runs `go test -race ./...`, `go vet ./...`, and `golangci-lint` (or `staticcheck`) on every push and pull request.
- **Automatic Release Builds (`.github/workflows/release.yml`):** triggered on version tags (`v*`) using GoReleaser (or native `go build` matrix) to publish signed checksums and prebuilt binaries for `darwin/arm64`, `darwin/amd64`, and `linux/amd64` to GitHub Releases.
- **Public-repo hygiene:**
  - `.gitignore` excludes local configs, tokens, logs, and test captures.
  - README clearly states the ToS risk and that users supply their own installed `agy` binary and accounts.

## Designer Calls to Confirm

These choices were filled in to keep the design complete; call out any you want changed:

1. **Per-`(account, model_group)` cooldowns (`gemini` vs `3p`):** derived from our live `retrieveUserQuotaSummary` check so a Claude/GPT `429` doesn't block Gemini on the same account.
2. **`0600` local file store (`~/.config/agy-pool/tokens.json`) instead of macOS Keychain:** avoids macOS Keychain ACL prompts every time the Go binary is rebuilt.
3. **Fail-open `agy` wrapper (`0.2s` health check against `127.0.0.1:8319/healthz`):** if `agy-pool` is stopped, `agy` still works directly against Google instead of failing.
4. **Dynamic OAuth credential extraction from the installed `agy` binary:** keeps the public repo 100% free of Google OAuth credentials and survives `agy` updates.
5. **Default 5-minute fallback cooldown** when `retrieveUserQuotaSummary` omits `resetTime` or fails.
6. **`accounts capture <alias>` instead of a custom browser OAuth flow:** captures the currently signed-in `agy` account from macOS Keychain (`gemini`/`antigravity`), guaranteeing identical OAuth client, scopes, and PKCE behavior to `agy` itself.
7. **First-frame SSE peek on `200 OK`:** buffers until the first non-comment SSE `data:` line before flushing `200 OK` headers to `agy`, so stream-embedded `RESOURCE_EXHAUSTED` errors also fail over cleanly.

## Left to the Builder

- Exact Go package layout (`cmd/agy-pool`, `internal/proxy`, `internal/router`, `internal/oauth`, `internal/store`, `internal/service`).
- Exact `launchd` plist XML template and `PATH` setup instructions printed by `agy-pool service install`.
- Unit and integration test harness using `httptest.Server` mocks for Cloud Code SSE streaming, `429` failover, `401` refresh retry, and concurrent singleflight refreshes.
- Exact GoReleaser vs plain GitHub Actions `go build` matrix YAML structure.
