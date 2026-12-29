# Smart Account Ordering Design

## Contents

- [Intent and Why](#intent-and-why)
- [Goals and Non-Goals](#goals-and-non-goals)
- [Approaches](#approaches)
- [Design](#design)
  - [Quota Snapshot Contract](#quota-snapshot-contract)
  - [Ranking Rules](#ranking-rules)
  - [Untouched Window Detection](#untouched-window-detection)
  - [Manual Switch Override and Pins](#manual-switch-override-and-pins)
  - [Status API and UI Ordering](#status-api-and-ui-ordering)
- [What Is Left to the Builder](#what-is-left-to-the-builder)

## Intent and Why

`agy-pool` currently routes traffic strictly in the static priority order stored in `config.json`.
Accounts whose weekly or 5-hour quota windows are already ticking and about to reset can sit unused behind untouched accounts, wasting expiring quota.

Smart ordering automatically prefers eligible accounts whose quota expires soonest (weekly first, 5-hour second), while keeping `config.json` as a deterministic tiebreaker and preserving manual switching.

## Goals and Non-Goals

- **Goal:** Prefer eligible accounts with usable quota whose weekly reset is soonest, using the 5-hour reset as tiebreaker, independently per model group (`gemini` and `3p`).
- **Goal:** Avoid random order jitter between untouched accounts whose upstream `reset_time` is `fetched_at + window`.
- **Goal:** Keep existing 24-hour conversation pins stable until expiry, failover, or manual switch.
- **Goal:** Keep manual `Switch` (menubar and `POST /accounts/switch`) working without being immediately overridden.
- **Goal:** Reflect the effective smart order in `GET /status`, `agy-pool status`, and the macOS menubar.
- **Non-Goal:** Automatically rewriting `config.json` on disk.
- **Non-Goal:** Adding a toggle or new config field; smart ordering is always on when cached quota is available and degrades cleanly to `config.json` order when quota has not been fetched yet.
- **Non-Goal:** Changing macOS menubar Swift UI layout (`AgyPoolBar` already renders `active` and `accounts` directly from `GET /status`).

## Approaches

- **Approach A (Selected): Dynamic per-group ranking in `Router`.**
  `Router` reads cached quota through a small read-only callback and ranks eligible accounts per `ModelGroup` at selection and status time.
  `config.json` stays untouched as the final tiebreaker, `gemini` and `3p` each get optimal ordering, and manual `Switch` sets an explicit override in `Router`.
- **Approach B (Rejected): Periodic auto-reorder of `config.json` during background refresh.**
  Simpler `Router`, but can only sort by one group (ignoring `3p`), mutates user-managed `config.json` every 5 minutes, and undoes manual menubar switches on the next refresh tick.

## Design

### Quota Snapshot Contract

`internal/quota` already imports `internal/router`, so `internal/router` defines a minimal quota view and lookup callback to avoid an import cycle.

```go
// BucketQuota describes one quota window (weekly or 5h) for a model group.
type BucketQuota struct {
	RemainingFraction float64    // remaining fraction in [0, 1]
	ResetTime         *time.Time // nil when omitted by upstream
}

// GroupQuota holds the cached weekly and 5h buckets for one (alias, group).
type GroupQuota struct {
	FetchedAt time.Time    // timestamp when the summary was fetched
	Weekly    *BucketQuota // nil if absent from summary
	FiveHour  *BucketQuota // nil if absent from summary
}

// QuotaLookup returns the latest cached GroupQuota for (alias, group).
type QuotaLookup func(alias string, group ModelGroup) (GroupQuota, bool)
```

`Router` accepts `SetQuotaLookup(fn QuotaLookup)`.
When `fn` is `nil` or returns `false` for an account, that account is treated as having usable, unstarted quota so routing falls back to `config.json` order.

### Ranking Rules

When selecting among eligible accounts (enabled, not suspended, no auth error, not cooling down for `group`), `Router` ranks candidates in this order:

1. **Manual override first:** If `manualOverride` matches an eligible candidate, it wins immediately.
2. **Usable quota before exhausted:** An account is considered cached-exhausted if either its `Weekly` or `FiveHour` bucket has `RemainingFraction <= 0.01` with `ResetTime != nil && ResetTime.After(now)`. Non-exhausted accounts always rank ahead of cached-exhausted accounts.
3. **Ticking weekly window, soonest reset first:** Accounts with a ticking `Weekly` window rank ahead of accounts without one, ordered by earliest `Weekly.ResetTime`.
4. **Ticking 5h window, soonest reset first:** When weekly rank is tied (both unstarted or identical `Weekly.ResetTime`), accounts with a ticking `FiveHour` window rank ahead of accounts without one, ordered by earliest `FiveHour.ResetTime`.
5. **Configured order:** Original index in `r.accounts` (`config.json` order) breaks any remaining tie.

### Untouched Window Detection

Cloud Code reports `reset_time ≈ fetched_at + 7d` (weekly) and `reset_time ≈ fetched_at + 5h` (5h) for untouched accounts, and omits `reset_time` for untouched `3p` buckets.
A bucket is treated as **ticking** if and only if:

- `ResetTime != nil && ResetTime.After(now)`
- AND (`RemainingFraction < 1.0` OR `ResetTime.Before(FetchedAt.Add(fullWindow - 5*time.Minute))`)

Where `fullWindow` is `7 * 24 * time.Hour` for `Weekly` and `5 * time.Hour` for `FiveHour`.
This prevents untouched accounts from swapping order due to sub-second differences in parallel quota fetch timestamps.

### Manual Switch Override and Pins

- **Conversation pins:** `Select` keeps existing 24-hour pins untouched as long as the pinned account remains eligible. Smart ordering applies to new conversations, expired/ineligible pins, and failovers.
- **Manual switch (`SwitchAll`):** Captures the currently effective Gemini primary as `prevPrimary`, records per-group manual overrides (`manualOverrides[GroupGemini]` and `manualOverrides[Group3P]`) in addition to promoting `alias` to index 0, clearing its cooldowns, and remapping active pins.
- **Clearing override:** A group's manual override clears when that account enters cooldown for that group (`MarkCooldown` / `Failover`), while suspension, auth error, disabling/removing in `UpdateAccounts`, `ClearManualOverride()` on `POST /reload`, or daemon restart clears all groups.

### Status API and UI Ordering

- `Router.SnapshotForGroup(group ModelGroup)` returns eligible accounts ordered by smart priority for `group`, followed by ineligible accounts in configured order.
- `admin.buildStatus` merges `TokenManager.HasAuthError`, re-partitions ineligible accounts to the end, resolves `StatusResponse.Active` per group (`GroupGemini` and `Group3P`, with earliest-cooldown fallback), and returns `StatusResponse.Accounts` in `GroupGemini` smart order.
- `cmd/agy-pool/main.go` wires `qCache.LookupGroupQuota` into `rt.SetQuotaLookup(...)` and calls `rt.ClearManualOverride()` on `POST /reload`.

## What Is Left to the Builder

- Exact helper structure and adapter function translating `quota.Cache` entries into `router.GroupQuota`.
- Unit tests in `internal/router`, `internal/admin`, and `cmd/agy-pool` covering weekly-first ranking, 5h tiebreaker, untouched-window stability, cached-exhausted deprioritization, per-group independence, manual override lifecycle, and `/status` ordering.
- Rebuilding and restarting the local `agy-pool` binary/service if requested after verification.
