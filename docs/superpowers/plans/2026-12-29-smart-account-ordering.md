# Smart Account Ordering Implementation Plan

> **For agentic workers:** REQUIRED SUB-SKILL: Use superpowers:subagent-driven-development (recommended) or superpowers:executing-plans to implement this plan task-by-task. Steps use checkbox (`- [ ]`) syntax for tracking.

## Contents

- [Overview](#overview)
- [Global Constraints](#global-constraints)
- [Review Focus](#review-focus)
- [Task 1: Smart Ranking and Manual Override in Router](#task-1-smart-ranking-and-manual-override-in-router)
- [Task 2: Quota Cache Group Lookup Adapter](#task-2-quota-cache-group-lookup-adapter)
- [Task 3: Admin Status Ordering and Daemon Wiring](#task-3-admin-status-ordering-and-daemon-wiring)

## Overview

**Goal:** Automatically route each model group (`gemini` and `3p`) to the eligible account with usable quota whose weekly limit resets soonest (5-hour reset as tiebreaker), while preserving conversation pins and manual switching.

**Architecture:** `internal/router` gains a read-only `QuotaLookup` callback and dynamic per-group ranking (avoiding any import cycle with `internal/quota`), plus a `manualOverride` slot set by `SwitchAll`. `internal/quota.Cache` exposes a `LookupGroupQuota` adapter method, and `internal/admin` plus `cmd/agy-pool` wire the cache into `Router` and return smart-ordered accounts and active selections from `GET /status`.

**Tech Stack:** Go (standard library, `testing`, `net/http/httptest`).

**Spec:** `docs/superpowers/specs/2026-12-29-smart-account-ordering-design.md`

## Global Constraints

- `internal/router` must not import `internal/quota` (cycle prevention; `internal/quota` already imports `internal/router`).
- Exhausted threshold is `RemainingFraction <= 0.01` when `ResetTime != nil && ResetTime.After(now)`.
- Untouched window margin is `5 * time.Minute` (`weeklyWindow = 7 * 24 * time.Hour`, `fiveHourWindow = 5 * time.Hour`).
- A bucket is ticking iff `ResetTime != nil && ResetTime.After(now)` and (`RemainingFraction < 1.0` or `ResetTime.Before(FetchedAt.Add(fullWindow - 5*time.Minute))`).
- Existing 24-hour conversation pins stay pinned until expiry, failover/ineligibility, or `SwitchAll`.
- `config.json` is never auto-rewritten by smart ordering.
- All Go comments must pass `comment_standards_test.go` (no spec/task locators, no banned ALL-CAPS emphasis words, <= 68-col indented ASCII diagrams, no hardcoded home paths).

## Review Focus

1. **Untouched-window fetch jitter:** Two untouched accounts with `RemainingFraction == 1.0` and `ResetTime == FetchedAt + 7d` differing by 1 second must keep their `config.json` order instead of flipping.
2. **Stale expired exhaustion:** A cached bucket with `RemainingFraction == 0.0` whose `ResetTime <= now` has already reset and must not be treated as exhausted or ticking.
3. **Newly started ticking window:** A bucket with `RemainingFraction == 0.99` and `ResetTime == FetchedAt + 6d23h59m` (within the 5-minute untouched margin) must still count as ticking because `RemainingFraction < 1.0`.
4. **Manual override auto-clear:** A manual `SwitchAll` override beats smart ordering while healthy, and clears automatically when that account enters cooldown, is suspended, gets an auth error, is disabled/removed, or on `ClearManualOverride()` (`POST /reload`).
5. **Missing or partial quota snapshots:** Accounts missing from `QuotaLookup` or having `nil` `ResetTime` (such as unused `3p` buckets) must rank behind ticking accounts and ahead of cached-exhausted accounts, preserving `config.json` order among themselves.

---

### Task 1: Smart Ranking and Manual Override in Router

**Files:**
- Modify: `internal/router/router.go`
- Test: `internal/router/router_test.go`

**Interfaces:**
- Consumes: `store.AccountConfig`
- Produces:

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

func (r *Router) SetQuotaLookup(fn QuotaLookup)                        // attaches optional quota reader
func (r *Router) ClearManualOverride()                                 // clears manual switch override
func (r *Router) SnapshotForGroup(group ModelGroup) ([]AccountStatus, int) // smart-ordered snapshot for group
```

- [ ] **Step 1: Write failing unit tests in `internal/router/router_test.go`**

Add tests covering:
- `TestSmartOrderingWeeklyFirstAnd5HTiebreaker`:
  - `acct1` untouched (`remaining=1.0`, weekly `now+7d`, 5h `now+5h`), `acct2` weekly `now+2d` (`remaining=1.0`), `acct3` weekly `now+12h` (`remaining=0.8`). Assert `Select("", GroupGemini)` picks `acct3`, and `SnapshotForGroup(GroupGemini)` returns `[acct3, acct2, acct1]`.
  - When two accounts have identical weekly reset (or both untouched) and `acct2` has ticking 5h `now+2h` while `acct1` has untouched 5h `now+5h`, assert `Select("", GroupGemini)` picks `acct2`.
- `TestSmartOrderingUntouchedWindowStability`:
  - `acct1` (`FetchedAt=now`, weekly `now+7d`, `remaining=1.0`) and `acct2` (`FetchedAt=now-1s`, weekly `now+7d-1s`, `remaining=1.0`). Assert `Select("", GroupGemini)` keeps `config.json` order (`acct1`), not `acct2`.
  - `acct2` with `RemainingFraction=0.99` and `ResetTime=FetchedAt+7d-1m` (within 5m margin) beats untouched `acct1`.
- `TestSmartOrderingExhaustedAndExpiredReset`:
  - `acct1` has cached `weekly` `RemainingFraction=0.0` with `ResetTime=now+2h`; `acct2` is untouched. Assert `Select("", GroupGemini)` picks `acct2` (cached-exhausted deprioritized).
  - Advance clock past `acct1`'s `ResetTime`; assert `acct1` is no longer treated as exhausted or ticking and wins again by `config.json` order.
- `TestSmartOrderingPerGroupAndMissingQuota`:
  - `acct2` has ticking `gemini-weekly` (`now+1d`) and `nil` `3p` reset times; `acct1` has untouched `gemini` and ticking `3p-weekly` (`now+6h`); `acct3` has no quota cache entry. Assert `Select("", GroupGemini)` picks `acct2`, `Select("", Group3P)` picks `acct1`, and `acct3` ranks ahead of a cached-exhausted account.
- `TestSmartOrderingPreservesPinsAndManualOverrideLifecycle`:
  - Active conversation pinned to `acct1` stays on `acct1` even when `acct2` has a sooner weekly reset.
  - `SwitchAll("acct1")` sets manual override so new conversations pick `acct1` over ticking `acct2`.
  - Putting `acct1` into cooldown (or calling `MarkSuspended`, `MarkAuthError(true)`, disabling via `UpdateAccounts`, or `ClearManualOverride`) clears the override so `acct2` wins again.

- [ ] **Step 2: Run router tests to verify they fail**

```sh
go test -v ./internal/router/... -run TestSmartOrdering
```

Expected: FAIL (undefined `BucketQuota`, `GroupQuota`, `SetQuotaLookup`, `ClearManualOverride`, `SnapshotForGroup`).

- [ ] **Step 3: Implement smart ranking and manual override in `internal/router/router.go`**

Implement:
- `BucketQuota`, `GroupQuota`, `QuotaLookup` types and constants (`quotaExhaustedThreshold = 0.01`, `weeklyWindow = 7 * 24 * time.Hour`, `fiveHourWindow = 5 * time.Hour`, `untouchedWindowMargin = 5 * time.Minute`).
- `quotaLookup QuotaLookup` and `manualOverride string` fields on `Router`.
- `SetQuotaLookup(fn QuotaLookup)` and `ClearManualOverride()`.
- `rankEligibleAccountsLocked(group ModelGroup, now time.Time, excludeAlias string) []store.AccountConfig` applying the 5-tier comparison (manual override -> non-exhausted -> ticking weekly soonest -> ticking 5h soonest -> config index).
- Update `pickFirstEligibleLocked` to select the first account from `rankEligibleAccountsLocked`.
- Update `SwitchAll` to set `r.manualOverride = alias`.
- Clear `r.manualOverride` in `setCooldownLocked` (when setting an active cooldown on `manualOverride`), `MarkSuspended`, `MarkAuthError(alias, true)`, and `UpdateAccounts` (if `manualOverride` is missing or disabled).
- Add `SnapshotForGroup(group ModelGroup) ([]AccountStatus, int)` returning eligible accounts in smart-ranked order for `group`, followed by ineligible accounts in configured order.

- [ ] **Step 4: Run router tests to verify they pass**

```sh
go test -v -race ./internal/router/...
```

Expected: PASS (all existing and new tests).

- [ ] **Step 5: Commit Task 1**

```sh
git add internal/router/router.go internal/router/router_test.go
git commit -m "router: add weekly-first smart account ranking and manual override"
```

---

### Task 2: Quota Cache Group Lookup Adapter

**Files:**
- Modify: `internal/quota/cache.go`
- Modify: `internal/quota/client_test.go`

**Interfaces:**
- Consumes: `router.ModelGroup`, `router.GroupQuota`, `router.BucketQuota`
- Produces:

```go
// LookupGroupQuota returns the cached weekly and 5h buckets for (alias, group).
func (c *Cache) LookupGroupQuota(alias string, group router.ModelGroup) (router.GroupQuota, bool)
```

- [ ] **Step 1: Write failing unit tests in `internal/quota/client_test.go`**

Add `TestCacheLookupGroupQuota` covering:
- Nil cache or missing alias returns `(router.GroupQuota{}, false)`.
- Populated `AccountQuota` with `gemini-weekly`, `gemini-5h`, `3p-weekly` (nil `ResetTime`), `3p-5h` (nil `ResetTime`):
  - `LookupGroupQuota("a1", router.GroupGemini)` returns `FetchedAt`, `Weekly` (with cloned `ResetTime`), and `FiveHour`.
  - `LookupGroupQuota("a1", router.Group3P)` returns `Weekly` and `FiveHour` with `ResetTime == nil`.
- Mutating the returned `ResetTime` does not mutate cached data.

- [ ] **Step 2: Run quota tests to verify they fail**

```sh
go test -v ./internal/quota/... -run TestCacheLookupGroupQuota
```

Expected: FAIL (undefined `LookupGroupQuota`).

- [ ] **Step 3: Implement `LookupGroupQuota` in `internal/quota/cache.go`**

Match buckets by `groupBucketPrefix(group)` (`"gemini-"` or `"3p-"`) and `Window` (`"weekly"` / `"5h"`, falling back to `BucketID` suffix `"-weekly"` / `"-5h"`). Clone `ResetTime` pointers defensively.

- [ ] **Step 4: Run quota tests to verify they pass**

```sh
go test -v -race ./internal/quota/...
```

Expected: PASS.

- [ ] **Step 5: Commit Task 2**

```sh
git add internal/quota/cache.go internal/quota/client_test.go
git commit -m "quota: expose LookupGroupQuota adapter on Cache"
```

---

### Task 3: Admin Status Ordering and Daemon Wiring

**Files:**
- Modify: `internal/admin/server.go`
- Modify: `internal/admin/server_test.go`
- Modify: `cmd/agy-pool/main.go`
- Modify: `cmd/agy-pool/main_test.go`

**Interfaces:**
- Consumes: `(*router.Router).SetQuotaLookup`, `(*router.Router).ClearManualOverride`, `(*router.Router).SnapshotForGroup`, `(*quota.Cache).LookupGroupQuota`
- Produces: Smart-ordered `StatusResponse.Accounts` and `StatusResponse.Active` from `GET /status`, reload clearing manual override, and `runServe` wiring `qCache.LookupGroupQuota` into `rt`.

- [ ] **Step 1: Write failing tests in `internal/admin/server_test.go` and `cmd/agy-pool/main_test.go`**

In `internal/admin/server_test.go`:
- `TestAdminStatusUsesSmartOrderingPerGroup`:
  - Configure `acct1` (untouched `gemini`, ticking `3p-weekly` in 6h) and `acct2` (ticking `gemini-weekly` in 1d, untouched `3p`), attach `qCache.LookupGroupQuota` to `rt`, and call `GET /status`.
  - Assert `StatusResponse.Active["gemini"] == "acct2"`, `StatusResponse.Active["3p"] == "acct1"`, and `StatusResponse.Accounts[0].Alias == "acct2"`.
- `TestAdminReloadClearsManualSwitchOverride`:
  - After `POST /accounts/switch` to `acct1` (while `acct2` has ticking `gemini-weekly`), assert `GET /status` reports `Active["gemini"] == "acct1"`.
  - Call `POST /reload` and assert `GET /status` returns to `Active["gemini"] == "acct2"`.

In `cmd/agy-pool/main_test.go`:
- Verify `runServe` (or the daemon wiring helper if tested directly) connects `qCache` to `rt` so cached quota updates affect `GET /status` ordering.

- [ ] **Step 2: Run admin and CLI tests to verify they fail**

```sh
go test -v ./internal/admin/... -run 'TestAdminStatusUsesSmartOrderingPerGroup|TestAdminReloadClearsManualSwitchOverride'
```

Expected: FAIL (`Accounts[0]` and `Active["gemini"]` remain `acct1`).

- [ ] **Step 3: Update `internal/admin/server.go` and `cmd/agy-pool/main.go`**

- In `internal/admin/server.go`:
  - Update `buildStatus` to call `opts.Router.SnapshotForGroup(router.GroupGemini)` for `StatusResponse.Accounts`, and compute `StatusResponse.Active` per group (`GroupGemini`, `Group3P`) using `opts.Router.SnapshotForGroup(group)` with `opts.Tokens.HasAuthError` merged.
  - Update `handleReload` to call `rt.ClearManualOverride()`.
- In `cmd/agy-pool/main.go`:
  - In `runServe`, call `rt.SetQuotaLookup(qCache.LookupGroupQuota)`.

- [ ] **Step 4: Run full test suite including comment standards**

```sh
go test -race ./...
```

Expected: PASS across all packages, including `TestCommentStandardsAndHygiene`.

- [ ] **Step 5: Commit Task 3**

```sh
git add internal/admin/server.go internal/admin/server_test.go cmd/agy-pool/main.go cmd/agy-pool/main_test.go
git commit -m "admin: serve smart-ordered status and wire quota cache into router"
```
