// Package router implements weekly-first smart account ranking (with configured
// fill-first fallback), per-group cooldowns, 24h TTL conversation pinning, and
// failover UUIDv4 ID remapping.
package router

import (
	"cmp"
	"crypto/rand"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/amryadam/agy-pool/internal/store"
)

var (
	// ErrAccountNotFound is returned when an operation targets an unknown alias.
	ErrAccountNotFound = errors.New("router: account not found")
	// ErrAccountDisabled is returned when switching to a disabled account.
	ErrAccountDisabled = errors.New("router: account is disabled")
	// ErrAccountSuspended is returned when switching to a suspended account.
	ErrAccountSuspended = errors.New("router: account is suspended")
	// ErrAccountAuthError is returned when switching to an account with an auth error.
	ErrAccountAuthError = errors.New("router: account has auth error")
)

// ModelGroup identifies a quota bucket family.
type ModelGroup string

const (
	// GroupGemini covers Gemini and default/unspecified models.
	GroupGemini ModelGroup = "gemini"
	// Group3P covers third-party models such as Claude and GPT.
	Group3P ModelGroup = "3p"

	pinTTL                  = 24 * time.Hour
	quotaExhaustedThreshold = 0.01
	weeklyWindow            = 7 * 24 * time.Hour
	fiveHourWindow          = 5 * time.Hour
	untouchedWindowMargin   = 5 * time.Minute

	// cooldownMinHold is how long after a rate limit a quota summary must be
	// fetched before it can lift the cooldown. It absorbs upstream quota lag and
	// keeps short rate limits that never exhausted a bucket in force.
	cooldownMinHold = 5 * time.Minute
)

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
//
// Locking: Router invokes QuotaLookup while holding its internal mutex.
// Implementations must be fast, read-only, and never call back into Router.
type QuotaLookup func(alias string, group ModelGroup) (GroupQuota, bool)

// RemappedIDs holds freshly generated RFC 4122 UUIDv4 identifiers assigned to a
// conversation after failover so no conversation ID is shared across accounts.
type RemappedIDs struct {
	CascadeID    string
	TrajectoryID string
	SessionID    string
}

// RouteDecision is the result of selecting an account for a request.
type RouteDecision struct {
	Alias string
	Remap *RemappedIDs // nil on initial account; non-nil after failover
}

// AccountStatus summarizes the current routing state of a configured account.
type AccountStatus struct {
	Alias     string                   `json:"alias"`
	Email     string                   `json:"email"`
	Enabled   bool                     `json:"enabled"`
	Suspended bool                     `json:"suspended"`
	AuthError bool                     `json:"auth_error"`
	Pins      int                      `json:"pins"`
	Cooldowns map[ModelGroup]time.Time `json:"cooldowns,omitempty"`
}

type pinEntry struct {
	alias    string
	remap    *RemappedIDs
	lastUsed time.Time
}

type cooldownEntry struct {
	since time.Time // most recent rate limit
	until time.Time
}

// Router manages weekly-first smart account selection, conversation
// stickiness, per-(account, group) cooldowns, suspension/auth-error
// quarantine, and failover ID remapping.
//
//     Select(cascadeID, group)
//       -> prune expired 24h pins
//       -> pinned & eligible -> touch lastUsed -> return pin
//       -> otherwise rank eligible accounts:
//            1. manual override (set by SwitchAll until cleared)
//            2. non-exhausted (buckets > 0.01 or reset nil/past)
//            3. ticking weekly reset soonest
//            4. ticking 5h reset soonest
//            5. configured account order
//       -> pinned on another account -> new UUIDv4 remap
//       -> fresh conversation -> nil remap (untouched raw IDs)
//
// A cooldown ends at its reset time, or earlier once a newer quota summary
// shows every bucket in the group usable again.
//
// Locking: mu guards all mutable routing state; callers receive value copies.
type Router struct {
	mu              sync.Mutex
	accounts        []store.AccountConfig
	pins            map[string]*pinEntry
	cooldowns       map[string]map[ModelGroup]cooldownEntry
	suspended       map[string]bool
	authErr         map[string]bool
	quotaLookup     QuotaLookup
	manualOverrides map[ModelGroup]string
	now             func() time.Time
}

// New constructs a Router with the given priority-ordered accounts and clock.
// If now is nil, time.Now is used.
func New(accounts []store.AccountConfig, now func() time.Time) *Router {
	if now == nil {
		now = time.Now
	}
	return &Router{
		accounts:        slices.Clone(accounts),
		pins:            make(map[string]*pinEntry),
		cooldowns:       make(map[string]map[ModelGroup]cooldownEntry),
		suspended:       make(map[string]bool),
		authErr:         make(map[string]bool),
		manualOverrides: make(map[ModelGroup]string),
		now:             now,
	}
}

// ClassifyModel maps a model name to its quota group.
//
// Examples: "claude-opus-5-5" -> Group3P, "gpt-5" -> Group3P, "gemini-2.5-pro" -> GroupGemini.
func ClassifyModel(model string) ModelGroup {
	m := strings.ToLower(strings.TrimSpace(model))
	if strings.Contains(m, "claude") || strings.Contains(m, "gpt") {
		return Group3P
	}
	return GroupGemini
}

// SetQuotaLookup attaches an optional quota reader used to rank eligible
// accounts per model group and to lift cooldowns whose quota recovered early.
// Passing nil falls back to configured order and fixed cooldown deadlines.
func (r *Router) SetQuotaLookup(fn QuotaLookup) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.quotaLookup = fn
}

// ClearManualOverride removes all active per-group manual switch overrides so
// new selections follow smart ranking immediately.
func (r *Router) ClearManualOverride() {
	r.mu.Lock()
	defer r.mu.Unlock()
	clear(r.manualOverrides)
}

// UpdateAccounts replaces the configured priority-ordered account list and
// clears any manual override whose alias is missing or disabled.
func (r *Router) UpdateAccounts(accounts []store.AccountConfig) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.accounts = slices.Clone(accounts)
	if len(r.manualOverrides) == 0 {
		return
	}
	enabled := make(map[string]bool, len(r.accounts))
	for _, acct := range r.accounts {
		if acct.Enabled {
			enabled[acct.Alias] = true
		}
	}
	for grp, alias := range r.manualOverrides {
		if !enabled[alias] {
			delete(r.manualOverrides, grp)
		}
	}
}

// SwitchAll promotes alias to priority index 0, records it as the manual
// override until cleared, clears any active cooldowns on alias, and re-pins
// every active conversation currently pinned on another account onto alias
// with a fresh UUIDv4 tuple.
//
// Rejects unknown aliases with ErrAccountNotFound and ineligible targets with
// ErrAccountDisabled, ErrAccountSuspended, or ErrAccountAuthError without
// mutating routing state.
func (r *Router) SwitchAll(alias string) (prevPrimary string, pinsMoved int, err error) {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	r.evictExpiredPinsLocked(now)

	// 1. Validate that alias exists and is eligible to receive traffic.
	targetIdx := -1
	for i, acct := range r.accounts {
		if acct.Alias == alias {
			targetIdx = i
			break
		}
	}
	if targetIdx < 0 {
		return "", 0, fmt.Errorf("%w: %q", ErrAccountNotFound, alias)
	}
	if !r.accounts[targetIdx].Enabled {
		return "", 0, fmt.Errorf("%w: %q", ErrAccountDisabled, alias)
	}
	if r.suspended[alias] {
		return "", 0, fmt.Errorf("%w: %q", ErrAccountSuspended, alias)
	}
	if r.authErr[alias] {
		return "", 0, fmt.Errorf("%w: %q", ErrAccountAuthError, alias)
	}

	// 2. Capture effective primary before mutating state, then promote alias to index 0.
	if active, ok := r.pickFirstEligibleLocked(GroupGemini, now, ""); ok {
		prevPrimary = active
	} else {
		prevPrimary = r.accounts[0].Alias
	}
	if targetIdx > 0 {
		target := r.accounts[targetIdx]
		copy(r.accounts[1:targetIdx+1], r.accounts[0:targetIdx])
		r.accounts[0] = target
	}

	// 3. Record per-group manual overrides, clear cooldowns on alias, and re-pin other conversations.
	r.manualOverrides[GroupGemini] = alias
	r.manualOverrides[Group3P] = alias
	delete(r.cooldowns, alias)
	for _, pin := range r.pins {
		if pin.alias == alias {
			continue
		}
		pin.alias = alias
		pin.remap = newRemappedIDs()
		pin.lastUsed = now
		pinsMoved++
	}

	return prevPrimary, pinsMoved, nil
}

// Select chooses an eligible account for the given conversation and model group.
// Empty cascadeIDs route to the highest-ranked eligible account without creating a pin entry.
func (r *Router) Select(cascadeID string, group ModelGroup) (RouteDecision, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	r.evictExpiredPinsLocked(now)

	if cascadeID != "" {
		if pin, ok := r.pins[cascadeID]; ok {
			if r.isEligibleAliasLocked(pin.alias, group, now) {
				pin.lastUsed = now
				return RouteDecision{
					Alias: pin.alias,
					Remap: cloneRemap(pin.remap),
				}, true
			}
			// Pinned account is no longer eligible; move to next available account
			// with fresh remapped IDs so the original cascade_id is never shared.
			nextAlias, ok := r.pickFirstEligibleLocked(group, now, "")
			if !ok {
				return RouteDecision{}, false
			}
			remap := newRemappedIDs()
			pin.alias = nextAlias
			pin.remap = remap
			pin.lastUsed = now
			return RouteDecision{
				Alias: nextAlias,
				Remap: cloneRemap(remap),
			}, true
		}
	}

	alias, ok := r.pickFirstEligibleLocked(group, now, "")
	if !ok {
		return RouteDecision{}, false
	}

	if cascadeID != "" {
		r.pins[cascadeID] = &pinEntry{
			alias:    alias,
			remap:    nil,
			lastUsed: now,
		}
	}
	return RouteDecision{Alias: alias, Remap: nil}, true
}

// SelectEarliestCooldown chooses the enabled, non-suspended, non-auth-error
// account with the earliest cooldown for group when no account is immediately
// eligible. For pinned conversations, it preserves the existing Remap when
// staying on the same account and generates a fresh UUIDv4 Remap when moving
// to a different account.
func (r *Router) SelectEarliestCooldown(cascadeID string, group ModelGroup) (RouteDecision, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	r.evictExpiredPinsLocked(now)

	var (
		bestAlias string
		bestTime  time.Time
	)
	for _, acct := range r.accounts {
		if !acct.Enabled || r.suspended[acct.Alias] || r.authErr[acct.Alias] {
			continue
		}
		if !r.isCoolingDownLocked(acct.Alias, group, now) {
			bestAlias = acct.Alias
			break
		}
		until := r.cooldowns[acct.Alias][group].until
		if bestAlias == "" || until.Before(bestTime) {
			bestAlias = acct.Alias
			bestTime = until
		}
	}
	if bestAlias == "" {
		return RouteDecision{}, false
	}

	if cascadeID == "" {
		return RouteDecision{Alias: bestAlias, Remap: nil}, true
	}

	if pin, ok := r.pins[cascadeID]; ok {
		if pin.alias == bestAlias {
			pin.lastUsed = now
			return RouteDecision{
				Alias: pin.alias,
				Remap: cloneRemap(pin.remap),
			}, true
		}
		remap := newRemappedIDs()
		pin.alias = bestAlias
		pin.remap = remap
		pin.lastUsed = now
		return RouteDecision{
			Alias: bestAlias,
			Remap: cloneRemap(remap),
		}, true
	}

	r.pins[cascadeID] = &pinEntry{
		alias:    bestAlias,
		remap:    nil,
		lastUsed: now,
	}
	return RouteDecision{Alias: bestAlias, Remap: nil}, true
}

// MarkCooldown puts (alias, group) into cooldown until the specified time, or
// until a later quota summary shows the group has recovered.
func (r *Router) MarkCooldown(alias string, group ModelGroup, until time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.setCooldownLocked(alias, group, until, r.now())
}

// MarkSuspended quarantines an account across all model groups until cleared.
func (r *Router) MarkSuspended(alias string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.suspended[alias] = true
	r.clearManualOverrideForAliasLocked(alias)
}

// ClearSuspended removes the suspension quarantine from an account.
func (r *Router) ClearSuspended(alias string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	delete(r.suspended, alias)
}

// MarkAuthError records or clears an authentication error for an account.
// Accounts with auth_error=true are skipped during routing.
func (r *Router) MarkAuthError(alias string, hasErr bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if hasErr {
		r.authErr[alias] = true
		r.clearManualOverrideForAliasLocked(alias)
		return
	}
	delete(r.authErr, alias)
}

// Failover marks (failedAlias, group) in cooldown until until, selects the next
// highest-ranked eligible account (excluding failedAlias), and for non-empty
// cascadeIDs generates a fresh UUIDv4 tuple bound to the new account.
// If cascadeID has already been moved to a different eligible account by a
// concurrent failover, that existing pin and Remap are reused.
func (r *Router) Failover(cascadeID string, failedAlias string, group ModelGroup, until time.Time) (RouteDecision, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	r.evictExpiredPinsLocked(now)
	r.setCooldownLocked(failedAlias, group, until, now)

	if cascadeID != "" {
		if pin, ok := r.pins[cascadeID]; ok && pin.alias != failedAlias && r.isEligibleAliasLocked(pin.alias, group, now) {
			pin.lastUsed = now
			return RouteDecision{
				Alias: pin.alias,
				Remap: cloneRemap(pin.remap),
			}, true
		}
	}

	nextAlias, ok := r.pickFirstEligibleLocked(group, now, failedAlias)
	if !ok {
		return RouteDecision{}, false
	}

	if cascadeID == "" {
		return RouteDecision{Alias: nextAlias, Remap: nil}, true
	}

	remap := newRemappedIDs()
	r.pins[cascadeID] = &pinEntry{
		alias:    nextAlias,
		remap:    remap,
		lastUsed: now,
	}
	return RouteDecision{
		Alias: nextAlias,
		Remap: cloneRemap(remap),
	}, true
}

// Snapshot returns the current status of all configured accounts (in priority
// order) along with the count of active (non-expired) conversation pins.
func (r *Router) Snapshot() ([]AccountStatus, int) {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	r.evictExpiredPinsLocked(now)
	pinCounts := r.pinCountsLocked()

	statuses := make([]AccountStatus, 0, len(r.accounts))
	for _, acct := range r.accounts {
		statuses = append(statuses, r.accountStatusLocked(acct, pinCounts, now))
	}
	return statuses, len(r.pins)
}

// SnapshotForGroup returns eligible accounts in smart-ranked order for group,
// followed by ineligible accounts in configured order, along with the count of
// active (non-expired) conversation pins.
func (r *Router) SnapshotForGroup(group ModelGroup) ([]AccountStatus, int) {
	r.mu.Lock()
	defer r.mu.Unlock()

	now := r.now()
	r.evictExpiredPinsLocked(now)
	pinCounts := r.pinCountsLocked()

	eligible := r.rankEligibleAccountsLocked(group, now, "")
	statuses := make([]AccountStatus, 0, len(r.accounts))
	for _, acct := range eligible {
		statuses = append(statuses, r.accountStatusLocked(acct, pinCounts, now))
	}
	for _, acct := range r.accounts {
		if !r.isEligibleAccountLocked(acct, group, now) {
			statuses = append(statuses, r.accountStatusLocked(acct, pinCounts, now))
		}
	}
	return statuses, len(r.pins)
}

func (r *Router) pinCountsLocked() map[string]int {
	pinCounts := make(map[string]int, len(r.accounts))
	for _, pin := range r.pins {
		pinCounts[pin.alias]++
	}
	return pinCounts
}

func (r *Router) accountStatusLocked(acct store.AccountConfig, pinCounts map[string]int, now time.Time) AccountStatus {
	var activeCooldowns map[ModelGroup]time.Time
	for grp, cd := range r.cooldowns[acct.Alias] {
		if !r.isCoolingDownLocked(acct.Alias, grp, now) {
			continue
		}
		if activeCooldowns == nil {
			activeCooldowns = make(map[ModelGroup]time.Time)
		}
		activeCooldowns[grp] = cd.until
	}
	return AccountStatus{
		Alias:     acct.Alias,
		Email:     acct.Email,
		Enabled:   acct.Enabled,
		Suspended: r.suspended[acct.Alias],
		AuthError: r.authErr[acct.Alias],
		Pins:      pinCounts[acct.Alias],
		Cooldowns: activeCooldowns,
	}
}

func (r *Router) setCooldownLocked(alias string, group ModelGroup, until time.Time, now time.Time) {
	if !until.After(now) {
		if cds, ok := r.cooldowns[alias]; ok {
			delete(cds, group)
			if len(cds) == 0 {
				delete(r.cooldowns, alias)
			}
		}
		return
	}
	cds, ok := r.cooldowns[alias]
	if !ok {
		cds = make(map[ModelGroup]cooldownEntry)
		r.cooldowns[alias] = cds
	}
	cds[group] = cooldownEntry{since: now, until: until}
	if r.manualOverrides[group] == alias {
		delete(r.manualOverrides, group)
	}
}

func (r *Router) clearManualOverrideForAliasLocked(alias string) {
	for grp, ov := range r.manualOverrides {
		if ov == alias {
			delete(r.manualOverrides, grp)
		}
	}
}

// isCoolingDownLocked reports whether (alias, group) is cooling down, removing
// the cooldown when it has expired or quota has recovered early.
func (r *Router) isCoolingDownLocked(alias string, group ModelGroup, now time.Time) bool {
	cds, ok := r.cooldowns[alias]
	if !ok {
		return false
	}
	cd, ok := cds[group]
	if !ok {
		return false
	}
	if cd.until.After(now) && !r.hasQuotaRecoveredLocked(alias, group, cd.since) {
		return true
	}
	delete(cds, group)
	if len(cds) == 0 {
		delete(r.cooldowns, alias)
	}
	return false
}

// hasQuotaRecoveredLocked reports whether a summary fetched at least
// cooldownMinHold after since shows every reported bucket above the exhausted
// threshold. Missing quota data never counts as recovery.
func (r *Router) hasQuotaRecoveredLocked(alias string, group ModelGroup, since time.Time) bool {
	if r.quotaLookup == nil {
		return false
	}
	q, ok := r.quotaLookup(alias, group)
	if !ok || q.FetchedAt.Before(since.Add(cooldownMinHold)) {
		return false
	}
	if q.Weekly == nil && q.FiveHour == nil {
		return false
	}
	for _, b := range []*BucketQuota{q.Weekly, q.FiveHour} {
		if b != nil && b.RemainingFraction <= quotaExhaustedThreshold {
			return false
		}
	}
	return true
}

func (r *Router) isEligibleAccountLocked(acct store.AccountConfig, group ModelGroup, now time.Time) bool {
	if !acct.Enabled {
		return false
	}
	if r.suspended[acct.Alias] {
		return false
	}
	if r.authErr[acct.Alias] {
		return false
	}
	if r.isCoolingDownLocked(acct.Alias, group, now) {
		return false
	}
	return true
}

func (r *Router) isEligibleAliasLocked(alias string, group ModelGroup, now time.Time) bool {
	for _, acct := range r.accounts {
		if acct.Alias == alias {
			return r.isEligibleAccountLocked(acct, group, now)
		}
	}
	return false
}

type rankedAccount struct {
	acct           store.AccountConfig
	index          int
	manualOverride bool
	exhausted      bool
	weeklyTicking  bool
	weeklyReset    time.Time
	fiveHrTicking  bool
	fiveHrReset    time.Time
}

func (r *Router) rankEligibleAccountsLocked(group ModelGroup, now time.Time, excludeAlias string) []store.AccountConfig {
	candidates := make([]rankedAccount, 0, len(r.accounts))
	for i, acct := range r.accounts {
		if excludeAlias != "" && acct.Alias == excludeAlias {
			continue
		}
		if !r.isEligibleAccountLocked(acct, group, now) {
			continue
		}
		cand := rankedAccount{
			acct:           acct,
			index:          i,
			manualOverride: r.manualOverrides[group] != "" && acct.Alias == r.manualOverrides[group],
		}
		if r.quotaLookup != nil {
			if q, ok := r.quotaLookup(acct.Alias, group); ok {
				cand.exhausted = isBucketExhausted(q.Weekly, now) || isBucketExhausted(q.FiveHour, now)
				cand.weeklyReset, cand.weeklyTicking = bucketTickingReset(q.Weekly, q.FetchedAt, weeklyWindow, now)
				cand.fiveHrReset, cand.fiveHrTicking = bucketTickingReset(q.FiveHour, q.FetchedAt, fiveHourWindow, now)
			}
		}
		candidates = append(candidates, cand)
	}

	slices.SortFunc(candidates, compareRankedAccounts)
	out := make([]store.AccountConfig, len(candidates))
	for i, cand := range candidates {
		out[i] = cand.acct
	}
	return out
}

func (r *Router) pickFirstEligibleLocked(group ModelGroup, now time.Time, excludeAlias string) (string, bool) {
	ranked := r.rankEligibleAccountsLocked(group, now, excludeAlias)
	if len(ranked) == 0 {
		return "", false
	}
	return ranked[0].Alias, true
}

func isBucketExhausted(b *BucketQuota, now time.Time) bool {
	return b != nil && b.ResetTime != nil && b.ResetTime.After(now) && b.RemainingFraction <= quotaExhaustedThreshold
}

// bucketTickingReset returns the reset instant when b has an active window
// showing consumption or elapsed time beyond the untouched margin.
func bucketTickingReset(b *BucketQuota, fetchedAt time.Time, fullWindow time.Duration, now time.Time) (time.Time, bool) {
	if b == nil || b.ResetTime == nil || !b.ResetTime.After(now) {
		return time.Time{}, false
	}
	if b.RemainingFraction < 1.0 || b.ResetTime.Before(fetchedAt.Add(fullWindow-untouchedWindowMargin)) {
		return *b.ResetTime, true
	}
	return time.Time{}, false
}

func compareRankedAccounts(a, b rankedAccount) int {
	if a.manualOverride != b.manualOverride {
		if a.manualOverride {
			return -1
		}
		return 1
	}
	if a.exhausted != b.exhausted {
		if !a.exhausted {
			return -1
		}
		return 1
	}
	if c := compareTicking(a.weeklyTicking, a.weeklyReset, b.weeklyTicking, b.weeklyReset); c != 0 {
		return c
	}
	if c := compareTicking(a.fiveHrTicking, a.fiveHrReset, b.fiveHrTicking, b.fiveHrReset); c != 0 {
		return c
	}
	return cmp.Compare(a.index, b.index)
}

func compareTicking(aTicking bool, aReset time.Time, bTicking bool, bReset time.Time) int {
	if aTicking != bTicking {
		if aTicking {
			return -1
		}
		return 1
	}
	if !aTicking {
		return 0
	}
	return aReset.Compare(bReset)
}

func (r *Router) evictExpiredPinsLocked(now time.Time) {
	for id, pin := range r.pins {
		if now.Sub(pin.lastUsed) > pinTTL {
			delete(r.pins, id)
		}
	}
}

func newRemappedIDs() *RemappedIDs {
	return &RemappedIDs{
		CascadeID:    newUUIDv4(),
		TrajectoryID: newUUIDv4(),
		SessionID:    newUUIDv4(),
	}
}

func cloneRemap(in *RemappedIDs) *RemappedIDs {
	if in == nil {
		return nil
	}
	cp := *in
	return &cp
}

func newUUIDv4() string {
	var b [16]byte
	if _, err := rand.Read(b[:]); err != nil {
		panic(fmt.Sprintf("router: crypto/rand read failed: %v", err))
	}
	// Set version 4 (0100xxxx) and RFC 4122 variant (10xxxxxx).
	b[6] = (b[6] & 0x0f) | 0x40
	b[8] = (b[8] & 0x3f) | 0x80
	return fmt.Sprintf("%08x-%04x-%04x-%04x-%012x",
		b[0:4], b[4:6], b[6:8], b[8:10], b[10:16])
}
