# agy-pool

`agy-pool` is a standalone, zero-dependency Go reverse proxy and account pool manager for the Antigravity terminal CLI (`agy`).
It lets users with multiple personal Google AI Pro subscriptions pool quota across accounts without restarting running interactive `agy` sessions or unattended `agy -p` automation jobs.

## Purpose

Existing account switchers replace the active macOS Keychain entry and terminate running `agy` processes, interrupting active conversations and automated runs.
`agy-pool` sits on loopback HTTP in front of `agy`'s upstream Google endpoints and swaps `Authorization: Bearer` tokens transparently per request:

- **Cloud Code proxy (`127.0.0.1:8317`)** forwards to `https://daily-cloudcode-pa.googleapis.com`.
- **AICode proxy (`127.0.0.1:8318`)** forwards to `https://aicode.googleapis.com` (left unset by the default `agy` wrapper so `/voice live` gRPC connects over Google TLS directly).
- **Admin API (`127.0.0.1:8319`)** serves `/healthz`, `/status`, and `/reload` on loopback.

Requests use weekly-first smart account ranking per model group (`gemini` vs `3p`) — preferring eligible accounts with usable quota whose ticking weekly window resets soonest, then soonest ticking 5-hour window, with `config.json` order as tiebreaker — alongside 24-hour per-conversation (`cascade_id`) stickiness, independent per-group cooldowns, and transparent failover on `429` / `RESOURCE_EXHAUSTED` before response streaming begins.
A cooldown lasts until the quota reset time, but ends early when a quota refresh at least 5 minutes after the rate limit shows the group's quota is available again (for example after Google resets limits ahead of schedule).
Manual switches (`POST /accounts/switch` or the menu bar **Switch** button) override smart ranking for both groups until that group enters cooldown, or until the account is suspended, gets an auth error, is disabled/removed, `POST /reload` runs, or the daemon restarts.

## Disclaimer

> **Terms of Service Notice:** Pooling multiple personal Google AI Pro entitlements may violate Google's Antigravity Terms of Service and carries a risk of account suspension (`403 TOS_VIOLATION`).
> You must supply your own locally installed `agy` binary and your own accounts.
> This repository contains no OAuth client IDs, client secrets, or account credentials.
> Use at your own risk.

## Setup

### Requirements

- Go 1.24 or later (to build from source)
- macOS with the `agy` CLI installed (default path: `~/.local/bin/agy`)

### Build and Install

```shell
go build -o dist/agy-pool ./cmd/agy-pool
```

State and credentials are stored under `~/.config/agy-pool/` (directory mode `0700`, `config.json` and `tokens.json` mode `0600`).

### Quick Start

1. Sign in to `agy` with your first account, then capture it into the pool:

```shell
agy-pool accounts capture primary
```

2. Repeat for additional accounts after signing in with each one in `agy`:

```shell
agy-pool accounts capture secondary
```

3. Install the `launchd` LaunchAgent and the fail-open `agy` wrapper shim:

```shell
agy-pool service install
```

4. Ensure `~/.local/share/agy-pool/bin` appears before `~/.local/bin` in your `PATH`, and source `~/.local/share/agy-pool/env.sh` from `~/.zprofile` so direct `~/.local/bin/agy` invocations also route through `agy-pool` when the daemon is running and fall back directly to Google when stopped:

```shell
export PATH="$HOME/.local/share/agy-pool/bin:$HOME/.local/bin:$PATH"
[ -r "$HOME/.local/share/agy-pool/env.sh" ] && . "$HOME/.local/share/agy-pool/env.sh"
```

## CLI Commands

```shell
agy-pool serve                             # Run both proxies and local admin API (used by launchd)
agy-pool status                            # Show daemon health, active accounts, Gemini-ranked order, cooldowns, pins
agy-pool accounts capture <alias>          # Capture currently signed-in agy account from macOS Keychain
agy-pool accounts list                     # List configured accounts and auth status
agy-pool accounts order <a1> <a2> ...      # Set tiebreaker priority order in config.json (clears manual switch on reload)
agy-pool accounts enable <alias>           # Re-include an account in routing
agy-pool accounts disable <alias>          # Temporarily exclude an account from routing
agy-pool accounts remove <alias>           # Remove an account and its stored tokens
agy-pool service install                   # Install launchd LaunchAgent and fail-open wrapper shim
agy-pool service uninstall                 # Remove launchd LaunchAgent and wrapper shim
agy-pool service restart                   # Restart the launchd LaunchAgent
```

## Menu Bar App (`AgyPoolBar`)

`AgyPoolBar.app` is a native macOS 14+ SwiftUI menu bar companion app that polls the local `agy-pool` admin API (`127.0.0.1:8319`).
It displays the active primary account with live quota meters, lets you immediately switch accounts or toggle/unsuspend backup accounts, shows the recent switch and event feed, and provides quick daemon actions (config reload, config/log shortcuts, and Launch at Login).

### Build and Install `AgyPoolBar.app`

```shell
./macos/AgyPoolBar/scripts/bundle-app.sh /Applications/AgyPoolBar.app
open /Applications/AgyPoolBar.app
```

Running the script without arguments writes the ad-hoc signed bundle to `./dist/AgyPoolBar.app`.

### Structured Switch Logs

The daemon emits structured `logfmt` switch, cooldown, manual switch, token refresh, suspension, and toggle events to stdout, which `launchd` captures in `~/Library/Logs/agy-pool/agy-pool.stdout.log`.
The last 20 events are also exposed via `GET /status` and rendered in the **Switches** tab of `AgyPoolBar`.
