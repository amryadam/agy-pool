package router

import (
	"errors"
	"regexp"
	"sync"
	"testing"
	"time"

	"github.com/amryadam/agy-pool/internal/store"
)

var uuidV4Re = regexp.MustCompile(`^[0-9a-f]{8}-[0-9a-f]{4}-4[0-9a-f]{3}-[89ab][0-9a-f]{3}-[0-9a-f]{12}$`)

type fakeClock struct {
	mu  sync.Mutex
	now time.Time
}

func newFakeClock(start time.Time) *fakeClock {
	return &fakeClock{now: start}
}

func (c *fakeClock) Now() time.Time {
	c.mu.Lock()
	defer c.mu.Unlock()
	return c.now
}

func (c *fakeClock) Advance(d time.Duration) {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.now = c.now.Add(d)
}

func sampleAccounts() []store.AccountConfig {
	return []store.AccountConfig{
		{Alias: "acct1", Email: "one@example.com", Enabled: true},
		{Alias: "acct2", Email: "two@example.com", Enabled: true},
		{Alias: "acct3", Email: "three@example.com", Enabled: false},
	}
}

func TestClassifyModel(t *testing.T) {
	tests := []struct {
		model string
		want  ModelGroup
	}{
		{"claude-3-7-sonnet", Group3P},
		{"Claude-Opus-4", Group3P},
		{"gpt-4o", Group3P},
		{"GPT-OSS-120B", Group3P},
		{"gemini-2.5-pro", GroupGemini},
		{"GEMINI-2.5-FLASH", GroupGemini},
		{"", GroupGemini},
		{"unknown-model", GroupGemini},
	}

	for _, tc := range tests {
		if got := ClassifyModel(tc.model); got != tc.want {
			t.Errorf("ClassifyModel(%q) = %q, want %q", tc.model, got, tc.want)
		}
	}
}

func TestFillFirstAndPinStickiness(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC))
	r := New(sampleAccounts(), clk.Now)

	// Unlabeled request routes to first enabled account without creating a pin.
	dec, ok := r.Select("", GroupGemini)
	if !ok {
		t.Fatal("Select unlabeled: expected ok=true")
	}
	if dec.Alias != "acct1" || dec.Remap != nil {
		t.Fatalf("Select unlabeled = %+v, want acct1 with nil remap", dec)
	}
	if _, pins := r.Snapshot(); pins != 0 {
		t.Fatalf("expected 0 pins after unlabeled select, got %d", pins)
	}

	// Put acct1 into cooldown so conv-a pins to acct2.
	r.MarkCooldown("acct1", GroupGemini, clk.Now().Add(10*time.Minute))
	dec, ok = r.Select("conv-a", GroupGemini)
	if !ok || dec.Alias != "acct2" || dec.Remap != nil {
		t.Fatalf("Select conv-a = (%+v, %v), want (acct2/nil, true)", dec, ok)
	}

	// Advance clock past acct1 cooldown expiry.
	clk.Advance(15 * time.Minute)

	// conv-a must remain sticky on acct2 (no bounce-back to acct1).
	dec, ok = r.Select("conv-a", GroupGemini)
	if !ok || dec.Alias != "acct2" || dec.Remap != nil {
		t.Fatalf("Select conv-a after acct1 recovery = (%+v, %v), want (acct2/nil, true)", dec, ok)
	}

	// New conversation fills first available account (acct1).
	dec, ok = r.Select("conv-b", GroupGemini)
	if !ok || dec.Alias != "acct1" || dec.Remap != nil {
		t.Fatalf("Select conv-b = (%+v, %v), want (acct1/nil, true)", dec, ok)
	}
	if _, pins := r.Snapshot(); pins != 2 {
		t.Fatalf("expected 2 active pins, got %d", pins)
	}
}

func TestPerGroupCooldownIsolation(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC))
	r := New(sampleAccounts(), clk.Now)

	r.MarkCooldown("acct1", Group3P, clk.Now().Add(30*time.Minute))

	// 3p requests skip acct1 and land on acct2.
	dec3p, ok := r.Select("conv-3p", Group3P)
	if !ok || dec3p.Alias != "acct2" {
		t.Fatalf("Select 3p = (%+v, %v), want acct2", dec3p, ok)
	}

	// gemini requests still route to acct1.
	decGem, ok := r.Select("conv-gem", GroupGemini)
	if !ok || decGem.Alias != "acct1" {
		t.Fatalf("Select gemini = (%+v, %v), want acct1", decGem, ok)
	}
}

func TestFailoverRemapsIDsAndPersistsAcrossTurns(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC))
	r := New(sampleAccounts(), clk.Now)

	// Initial selection on acct1 has Remap == nil.
	initial, ok := r.Select("orig-cascade", Group3P)
	if !ok || initial.Alias != "acct1" || initial.Remap != nil {
		t.Fatalf("initial Select = (%+v, %v), want (acct1/nil, true)", initial, ok)
	}

	// Failover from acct1 to acct2 generates valid UUIDv4 tuple.
	fo, ok := r.Failover("orig-cascade", "acct1", Group3P, clk.Now().Add(10*time.Minute))
	if !ok {
		t.Fatal("Failover: expected ok=true")
	}
	if fo.Alias != "acct2" {
		t.Fatalf("Failover alias = %q, want acct2", fo.Alias)
	}
	if fo.Remap == nil {
		t.Fatal("Failover remap = nil, want non-nil RemappedIDs")
	}
	for name, val := range map[string]string{
		"CascadeID":    fo.Remap.CascadeID,
		"TrajectoryID": fo.Remap.TrajectoryID,
		"SessionID":    fo.Remap.SessionID,
	} {
		if !uuidV4Re.MatchString(val) {
			t.Errorf("%s = %q is not a valid RFC 4122 UUIDv4", name, val)
		}
	}
	if fo.Remap.CascadeID == fo.Remap.TrajectoryID ||
		fo.Remap.CascadeID == fo.Remap.SessionID ||
		fo.Remap.TrajectoryID == fo.Remap.SessionID {
		t.Fatalf("expected three distinct UUIDs, got %+v", fo.Remap)
	}

	// Even after acct1's cooldown expires, subsequent turns stay on acct2 with the exact same Remap.
	clk.Advance(20 * time.Minute)
	next, ok := r.Select("orig-cascade", Group3P)
	if !ok {
		t.Fatal("subsequent Select: expected ok=true")
	}
	if next.Alias != "acct2" {
		t.Fatalf("subsequent Select alias = %q, want acct2", next.Alias)
	}
	if next.Remap == nil || *next.Remap != *fo.Remap {
		t.Fatalf("subsequent Select remap = %+v, want %+v", next.Remap, fo.Remap)
	}
}

func TestFailoverConcurrentDuplicateReusesExistingPin(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC))
	r := New(sampleAccounts(), clk.Now)

	if dec, ok := r.Select("conv-dup", Group3P); !ok || dec.Alias != "acct1" {
		t.Fatalf("initial Select = (%+v, %v), want acct1", dec, ok)
	}

	first, ok := r.Failover("conv-dup", "acct1", Group3P, clk.Now().Add(10*time.Minute))
	if !ok || first.Alias != "acct2" || first.Remap == nil {
		t.Fatalf("first Failover = (%+v, %v), want acct2 with remap", first, ok)
	}

	clk.Advance(time.Minute)

	// Duplicate concurrent failover for the same failedAlias must reuse the existing pin and remap.
	second, ok := r.Failover("conv-dup", "acct1", Group3P, clk.Now().Add(10*time.Minute))
	if !ok {
		t.Fatal("second Failover: expected ok=true")
	}
	if second.Alias != first.Alias {
		t.Fatalf("second Failover alias = %q, want %q", second.Alias, first.Alias)
	}
	if second.Remap == nil || *second.Remap != *first.Remap {
		t.Fatalf("second Failover remap = %+v, want %+v", second.Remap, first.Remap)
	}
}

func TestSelectEarliestCooldownPreservesAndGeneratesRemap(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC))
	r := New(sampleAccounts(), clk.Now)

	// Case 1: conversation already failed over to acct2; both accounts now cooling down
	// with acct2 cooling earliest -> preserves existing Remap.
	if dec, ok := r.Select("conv-same", Group3P); !ok || dec.Alias != "acct1" {
		t.Fatalf("initial Select(conv-same) = (%+v, %v), want acct1", dec, ok)
	}
	fo, ok := r.Failover("conv-same", "acct1", Group3P, clk.Now().Add(30*time.Minute))
	if !ok || fo.Alias != "acct2" || fo.Remap == nil {
		t.Fatalf("Failover(conv-same) = (%+v, %v), want acct2 with remap", fo, ok)
	}
	r.MarkCooldown("acct2", Group3P, clk.Now().Add(10*time.Minute))

	sameDec, ok := r.SelectEarliestCooldown("conv-same", Group3P)
	if !ok {
		t.Fatal("SelectEarliestCooldown(conv-same): expected ok=true")
	}
	if sameDec.Alias != "acct2" {
		t.Fatalf("SelectEarliestCooldown(conv-same) alias = %q, want acct2", sameDec.Alias)
	}
	if sameDec.Remap == nil || *sameDec.Remap != *fo.Remap {
		t.Fatalf("SelectEarliestCooldown(conv-same) remap = %+v, want %+v", sameDec.Remap, fo.Remap)
	}

	// Case 2: conversation pinned to acct1, but acct2 cools earliest -> moves to acct2
	// with a fresh UUIDv4 Remap so the original cascade_id is never leaked across accounts.
	r2 := New(sampleAccounts(), clk.Now)
	if dec, ok := r2.Select("conv-move", Group3P); !ok || dec.Alias != "acct1" || dec.Remap != nil {
		t.Fatalf("initial Select(conv-move) = (%+v, %v), want acct1/nil", dec, ok)
	}
	r2.MarkCooldown("acct1", Group3P, clk.Now().Add(30*time.Minute))
	r2.MarkCooldown("acct2", Group3P, clk.Now().Add(10*time.Minute))

	moveDec, ok := r2.SelectEarliestCooldown("conv-move", Group3P)
	if !ok {
		t.Fatal("SelectEarliestCooldown(conv-move): expected ok=true")
	}
	if moveDec.Alias != "acct2" {
		t.Fatalf("SelectEarliestCooldown(conv-move) alias = %q, want acct2", moveDec.Alias)
	}
	if moveDec.Remap == nil {
		t.Fatal("SelectEarliestCooldown(conv-move) remap = nil, want fresh UUIDv4 remap")
	}
	for name, val := range map[string]string{
		"CascadeID":    moveDec.Remap.CascadeID,
		"TrajectoryID": moveDec.Remap.TrajectoryID,
		"SessionID":    moveDec.Remap.SessionID,
	} {
		if !uuidV4Re.MatchString(val) {
			t.Errorf("%s = %q is not a valid RFC 4122 UUIDv4", name, val)
		}
	}

	// Subsequent SelectEarliestCooldown on conv-move must reuse that persisted Remap.
	repeatDec, ok := r2.SelectEarliestCooldown("conv-move", Group3P)
	if !ok || repeatDec.Alias != "acct2" || repeatDec.Remap == nil || *repeatDec.Remap != *moveDec.Remap {
		t.Fatalf("repeat SelectEarliestCooldown(conv-move) = (%+v, %v), want acct2 with %+v", repeatDec, ok, moveDec.Remap)
	}
}

func TestSelectTransparentlyRepinsWithRemapWhenPinnedAccountIneligible(t *testing.T) {
	cases := []struct {
		name       string
		invalidate func(r *Router, clk *fakeClock)
	}{
		{
			name: "cooldown",
			invalidate: func(r *Router, clk *fakeClock) {
				r.MarkCooldown("acct1", Group3P, clk.Now().Add(10*time.Minute))
			},
		},
		{
			name: "suspended",
			invalidate: func(r *Router, _ *fakeClock) {
				r.MarkSuspended("acct1")
			},
		},
		{
			name: "auth_error",
			invalidate: func(r *Router, _ *fakeClock) {
				r.MarkAuthError("acct1", true)
			},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			clk := newFakeClock(time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC))
			r := New(sampleAccounts(), clk.Now)

			initial, ok := r.Select("conv-repin", Group3P)
			if !ok || initial.Alias != "acct1" || initial.Remap != nil {
				t.Fatalf("initial Select = (%+v, %v), want acct1/nil", initial, ok)
			}

			tc.invalidate(r, clk)

			repinned, ok := r.Select("conv-repin", Group3P)
			if !ok {
				t.Fatal("repinned Select: expected ok=true")
			}
			if repinned.Alias != "acct2" {
				t.Fatalf("repinned Select alias = %q, want acct2", repinned.Alias)
			}
			if repinned.Remap == nil {
				t.Fatal("repinned Select remap = nil, want fresh UUIDv4 remap")
			}
			for field, val := range map[string]string{
				"CascadeID":    repinned.Remap.CascadeID,
				"TrajectoryID": repinned.Remap.TrajectoryID,
				"SessionID":    repinned.Remap.SessionID,
			} {
				if !uuidV4Re.MatchString(val) {
					t.Errorf("%s = %q is not a valid RFC 4122 UUIDv4", field, val)
				}
			}

			// Subsequent Select must stay on acct2 with the exact same Remap.
			again, ok := r.Select("conv-repin", Group3P)
			if !ok || again.Alias != "acct2" || again.Remap == nil || *again.Remap != *repinned.Remap {
				t.Fatalf("subsequent Select = (%+v, %v), want acct2 with %+v", again, ok, repinned.Remap)
			}
		})
	}
}

func TestSuspendedAccountIsNeverSelected(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC))
	r := New(sampleAccounts(), clk.Now)

	r.MarkSuspended("acct1")

	for _, grp := range []ModelGroup{GroupGemini, Group3P} {
		dec, ok := r.Select("", grp)
		if !ok || dec.Alias != "acct2" {
			t.Fatalf("Select group %q while acct1 suspended = (%+v, %v), want acct2", grp, dec, ok)
		}
	}

	statuses, _ := r.Snapshot()
	if !statuses[0].Suspended {
		t.Fatal("expected Snapshot to report acct1 as suspended")
	}

	// Clearing suspension makes acct1 eligible again.
	r.ClearSuspended("acct1")
	dec, ok := r.Select("", GroupGemini)
	if !ok || dec.Alias != "acct1" {
		t.Fatalf("Select after ClearSuspended = (%+v, %v), want acct1", dec, ok)
	}
}

func TestPinTTLEvictionAfter24Hours(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC))
	r := New(sampleAccounts(), clk.Now)

	// Pin conv-ttl to acct2 by temporarily cooling down acct1.
	r.MarkCooldown("acct1", GroupGemini, clk.Now().Add(5*time.Minute))
	dec, ok := r.Select("conv-ttl", GroupGemini)
	if !ok || dec.Alias != "acct2" {
		t.Fatalf("initial Select = (%+v, %v), want acct2", dec, ok)
	}

	// Just under 24h: pin is still active.
	clk.Advance(23*time.Hour + 59*time.Minute)
	if _, pins := r.Snapshot(); pins != 1 {
		t.Fatalf("expected 1 pin before 24h TTL, got %d", pins)
	}

	// Past 24h since last use: pin is evicted.
	clk.Advance(2 * time.Minute)
	if _, pins := r.Snapshot(); pins != 0 {
		t.Fatalf("expected 0 pins after >24h TTL, got %d", pins)
	}

	// Selecting conv-ttl again now starts fresh on acct1 with Remap == nil.
	dec, ok = r.Select("conv-ttl", GroupGemini)
	if !ok || dec.Alias != "acct1" || dec.Remap != nil {
		t.Fatalf("Select after eviction = (%+v, %v), want (acct1/nil, true)", dec, ok)
	}
}

func TestAllAccountsInCooldownReturnsFalse(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC))
	r := New(sampleAccounts(), clk.Now)

	until := clk.Now().Add(15 * time.Minute)
	r.MarkCooldown("acct1", Group3P, until)
	r.MarkCooldown("acct2", Group3P, until)
	// acct3 is disabled, so no enabled account is available for Group3P.

	if dec, ok := r.Select("conv-none", Group3P); ok {
		t.Fatalf("expected ok=false when all enabled accounts in cooldown, got %+v", dec)
	}
}

func TestAuthErrorAndUpdateAccounts(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC))
	r := New(sampleAccounts(), clk.Now)

	r.MarkAuthError("acct1", true)
	dec, ok := r.Select("", GroupGemini)
	if !ok || dec.Alias != "acct2" {
		t.Fatalf("Select with acct1 auth error = (%+v, %v), want acct2", dec, ok)
	}

	statuses, _ := r.Snapshot()
	if !statuses[0].AuthError {
		t.Fatal("expected Snapshot to report acct1 auth_error=true")
	}

	r.MarkAuthError("acct1", false)
	dec, ok = r.Select("", GroupGemini)
	if !ok || dec.Alias != "acct1" {
		t.Fatalf("Select after clearing auth error = (%+v, %v), want acct1", dec, ok)
	}

	// Reorder accounts via UpdateAccounts.
	r.UpdateAccounts([]store.AccountConfig{
		{Alias: "acct2", Email: "two@example.com", Enabled: true},
		{Alias: "acct1", Email: "one@example.com", Enabled: true},
	})
	dec, ok = r.Select("", GroupGemini)
	if !ok || dec.Alias != "acct2" {
		t.Fatalf("Select after UpdateAccounts = (%+v, %v), want acct2", dec, ok)
	}
}

func TestSwitchAllPromotesClearsCooldownAndRemapsAllPins(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC))
	accounts := []store.AccountConfig{
		{Alias: "acct1", Email: "one@example.com", Enabled: true},
		{Alias: "acct2", Email: "two@example.com", Enabled: true},
		{Alias: "acct3", Email: "three@example.com", Enabled: true},
	}
	r := New(accounts, clk.Now)

	// Pin two conversations on acct1 and one on acct2.
	if dec, ok := r.Select("conv-1", GroupGemini); !ok || dec.Alias != "acct1" {
		t.Fatalf("Select(conv-1) = (%+v, %v), want acct1", dec, ok)
	}
	if dec, ok := r.Select("conv-2", Group3P); !ok || dec.Alias != "acct1" {
		t.Fatalf("Select(conv-2) = (%+v, %v), want acct1", dec, ok)
	}
	r.MarkCooldown("acct1", GroupGemini, clk.Now().Add(15*time.Minute))
	if dec, ok := r.Select("conv-on-target", GroupGemini); !ok || dec.Alias != "acct2" || dec.Remap != nil {
		t.Fatalf("Select(conv-on-target) = (%+v, %v), want acct2/nil", dec, ok)
	}

	// Put acct2 into cooldown as well; SwitchAll("acct2") must clear it.
	r.MarkCooldown("acct2", GroupGemini, clk.Now().Add(20*time.Minute))
	r.MarkCooldown("acct2", Group3P, clk.Now().Add(20*time.Minute))

	prevPrimary, pinsMoved, err := r.SwitchAll("acct2")
	if err != nil {
		t.Fatalf("SwitchAll(acct2): %v", err)
	}
	// acct1 and acct2 were both cooling down for GroupGemini, so acct3 was the effective primary.
	if prevPrimary != "acct3" {
		t.Errorf("prevPrimary = %q, want acct3", prevPrimary)
	}
	if pinsMoved != 2 {
		t.Errorf("pinsMoved = %d, want 2", pinsMoved)
	}

	// Verify priority order is [acct2, acct1, acct3] and acct2 cooldowns are cleared.
	statuses, activePins := r.Snapshot()
	if activePins != 3 {
		t.Fatalf("activePins = %d, want 3", activePins)
	}
	if len(statuses) != 3 || statuses[0].Alias != "acct2" || statuses[1].Alias != "acct1" || statuses[2].Alias != "acct3" {
		t.Fatalf("order after SwitchAll = %+v, want [acct2 acct1 acct3]", statuses)
	}
	if len(statuses[0].Cooldowns) != 0 {
		t.Errorf("acct2 cooldowns after SwitchAll = %+v, want empty", statuses[0].Cooldowns)
	}

	// Conversations moved from acct1 must now route to acct2 with fresh distinct UUIDv4 tuples.
	dec1, ok := r.Select("conv-1", GroupGemini)
	if !ok || dec1.Alias != "acct2" || dec1.Remap == nil {
		t.Fatalf("Select(conv-1) after SwitchAll = (%+v, %v), want acct2 with remap", dec1, ok)
	}
	dec2, ok := r.Select("conv-2", Group3P)
	if !ok || dec2.Alias != "acct2" || dec2.Remap == nil {
		t.Fatalf("Select(conv-2) after SwitchAll = (%+v, %v), want acct2 with remap", dec2, ok)
	}
	for label, rm := range map[string]*RemappedIDs{"conv-1": dec1.Remap, "conv-2": dec2.Remap} {
		for field, val := range map[string]string{
			"CascadeID":    rm.CascadeID,
			"TrajectoryID": rm.TrajectoryID,
			"SessionID":    rm.SessionID,
		} {
			if !uuidV4Re.MatchString(val) {
				t.Errorf("%s.%s = %q is not a valid RFC 4122 UUIDv4", label, field, val)
			}
		}
	}
	if dec1.Remap.CascadeID == dec2.Remap.CascadeID {
		t.Errorf("expected distinct remapped CascadeIDs across conversations, both got %q", dec1.Remap.CascadeID)
	}

	// Conversation already pinned on acct2 keeps its nil remap untouched.
	decTarget, ok := r.Select("conv-on-target", GroupGemini)
	if !ok || decTarget.Alias != "acct2" || decTarget.Remap != nil {
		t.Fatalf("Select(conv-on-target) after SwitchAll = (%+v, %v), want acct2/nil", decTarget, ok)
	}
}

func TestSwitchAllRejectsDisabledSuspendedAndAuthError(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC))
	r := New(sampleAccounts(), clk.Now)

	if _, _, err := r.SwitchAll("unknown"); !errors.Is(err, ErrAccountNotFound) {
		t.Errorf("SwitchAll(unknown) err = %v, want ErrAccountNotFound", err)
	}
	if _, _, err := r.SwitchAll("acct3"); !errors.Is(err, ErrAccountDisabled) {
		t.Errorf("SwitchAll(disabled) err = %v, want ErrAccountDisabled", err)
	}

	r.MarkSuspended("acct2")
	if _, _, err := r.SwitchAll("acct2"); !errors.Is(err, ErrAccountSuspended) {
		t.Errorf("SwitchAll(suspended) err = %v, want ErrAccountSuspended", err)
	}
	r.ClearSuspended("acct2")

	r.MarkAuthError("acct2", true)
	if _, _, err := r.SwitchAll("acct2"); !errors.Is(err, ErrAccountAuthError) {
		t.Errorf("SwitchAll(auth_error) err = %v, want ErrAccountAuthError", err)
	}

	// Verify account order was not mutated by any rejected call.
	statuses, _ := r.Snapshot()
	if statuses[0].Alias != "acct1" || statuses[1].Alias != "acct2" || statuses[2].Alias != "acct3" {
		t.Errorf("order mutated after rejected SwitchAll calls: %+v", statuses)
	}
}

func TestConcurrentAccess(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC))
	r := New(sampleAccounts(), clk.Now)
	now := clk.Now()
	lookup := func(alias string, group ModelGroup) (GroupQuota, bool) {
		return GroupQuota{
			FetchedAt: now,
			Weekly:    &BucketQuota{RemainingFraction: 0.7, ResetTime: timePtr(now.Add(24 * time.Hour))},
		}, true
	}
	r.SetQuotaLookup(lookup)

	var wg sync.WaitGroup
	for i := 0; i < 16; i++ {
		wg.Add(1)
		go func(id int) {
			defer wg.Done()
			for j := 0; j < 50; j++ {
				r.Select("conv-shared", GroupGemini)
				r.Select("", Group3P)
				r.Failover("conv-fo", "acct1", Group3P, clk.Now().Add(time.Minute))
				r.MarkCooldown("acct2", GroupGemini, clk.Now().Add(time.Second))
				r.MarkAuthError("acct2", j%2 == 0)
				r.Snapshot()
				r.SnapshotForGroup(GroupGemini)
				r.SnapshotForGroup(Group3P)
				if j%10 == 0 {
					_, _, _ = r.SwitchAll("acct1")
					r.ClearManualOverride()
					r.SetQuotaLookup(lookup)
				}
			}
		}(i)
	}
	wg.Wait()
}

func timePtr(t time.Time) *time.Time {
	cp := t
	return &cp
}

func TestSmartOrderingWeeklyFirstAnd5HTiebreaker(t *testing.T) {
	t.Run("weekly_soonest_ahead_of_untouched", func(t *testing.T) {
		clk := newFakeClock(time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC))
		now := clk.Now()
		accounts := []store.AccountConfig{
			{Alias: "acct1", Email: "one@example.com", Enabled: true},
			{Alias: "acct2", Email: "two@example.com", Enabled: true},
			{Alias: "acct3", Email: "three@example.com", Enabled: true},
			{Alias: "acct4", Email: "four@example.com", Enabled: false},
		}
		quotas := map[string]GroupQuota{
			"acct1": {
				FetchedAt: now,
				Weekly:    &BucketQuota{RemainingFraction: 1.0, ResetTime: timePtr(now.Add(7 * 24 * time.Hour))},
				FiveHour:  &BucketQuota{RemainingFraction: 1.0, ResetTime: timePtr(now.Add(5 * time.Hour))},
			},
			"acct2": {
				FetchedAt: now,
				Weekly:    &BucketQuota{RemainingFraction: 1.0, ResetTime: timePtr(now.Add(2 * 24 * time.Hour))},
				FiveHour:  &BucketQuota{RemainingFraction: 1.0, ResetTime: timePtr(now.Add(5 * time.Hour))},
			},
			"acct3": {
				FetchedAt: now,
				Weekly:    &BucketQuota{RemainingFraction: 0.8, ResetTime: timePtr(now.Add(12 * time.Hour))},
				FiveHour:  &BucketQuota{RemainingFraction: 0.9, ResetTime: timePtr(now.Add(4 * time.Hour))},
			},
		}

		r := New(accounts, clk.Now)
		r.SetQuotaLookup(func(alias string, group ModelGroup) (GroupQuota, bool) {
			if group != GroupGemini {
				return GroupQuota{}, false
			}
			q, ok := quotas[alias]
			return q, ok
		})

		dec, ok := r.Select("", GroupGemini)
		if !ok || dec.Alias != "acct3" {
			t.Fatalf("Select = (%+v, %v), want acct3", dec, ok)
		}

		statuses, pins := r.SnapshotForGroup(GroupGemini)
		if pins != 0 {
			t.Fatalf("pins = %d, want 0", pins)
		}
		wantOrder := []string{"acct3", "acct2", "acct1", "acct4"}
		if len(statuses) != len(wantOrder) {
			t.Fatalf("len(statuses) = %d, want %d (%+v)", len(statuses), len(wantOrder), statuses)
		}
		for i, want := range wantOrder {
			if statuses[i].Alias != want {
				t.Fatalf("statuses[%d].Alias = %q, want %q (all=%+v)", i, statuses[i].Alias, want, statuses)
			}
		}
	})

	t.Run("five_hour_tiebreaker_when_weekly_tied", func(t *testing.T) {
		cases := []struct {
			name   string
			weekly func(now time.Time) *BucketQuota
		}{
			{
				name: "both_untouched",
				weekly: func(now time.Time) *BucketQuota {
					return &BucketQuota{RemainingFraction: 1.0, ResetTime: timePtr(now.Add(7 * 24 * time.Hour))}
				},
			},
			{
				name: "identical_ticking_weekly",
				weekly: func(now time.Time) *BucketQuota {
					return &BucketQuota{RemainingFraction: 0.7, ResetTime: timePtr(now.Add(2 * 24 * time.Hour))}
				},
			},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				clk := newFakeClock(time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC))
				now := clk.Now()
				accounts := []store.AccountConfig{
					{Alias: "acct1", Email: "one@example.com", Enabled: true},
					{Alias: "acct2", Email: "two@example.com", Enabled: true},
				}
				quotas := map[string]GroupQuota{
					"acct1": {
						FetchedAt: now,
						Weekly:    tc.weekly(now),
						FiveHour:  &BucketQuota{RemainingFraction: 1.0, ResetTime: timePtr(now.Add(5 * time.Hour))},
					},
					"acct2": {
						FetchedAt: now,
						Weekly:    tc.weekly(now),
						FiveHour:  &BucketQuota{RemainingFraction: 0.6, ResetTime: timePtr(now.Add(2 * time.Hour))},
					},
				}

				r := New(accounts, clk.Now)
				r.SetQuotaLookup(func(alias string, group ModelGroup) (GroupQuota, bool) {
					q, ok := quotas[alias]
					return q, ok
				})

				dec, ok := r.Select("", GroupGemini)
				if !ok || dec.Alias != "acct2" {
					t.Fatalf("Select = (%+v, %v), want acct2", dec, ok)
				}
			})
		}
	})
}

func TestSmartOrderingUntouchedWindowStability(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC))
	now := clk.Now()
	accounts := []store.AccountConfig{
		{Alias: "acct1", Email: "one@example.com", Enabled: true},
		{Alias: "acct2", Email: "two@example.com", Enabled: true},
	}

	quotas := map[string]GroupQuota{
		"acct1": {
			FetchedAt: now,
			Weekly:    &BucketQuota{RemainingFraction: 1.0, ResetTime: timePtr(now.Add(7 * 24 * time.Hour))},
		},
		"acct2": {
			FetchedAt: now.Add(-time.Second),
			Weekly:    &BucketQuota{RemainingFraction: 1.0, ResetTime: timePtr(now.Add(7*24*time.Hour - time.Second))},
		},
	}

	r := New(accounts, clk.Now)
	r.SetQuotaLookup(func(alias string, group ModelGroup) (GroupQuota, bool) {
		q, ok := quotas[alias]
		return q, ok
	})

	dec, ok := r.Select("", GroupGemini)
	if !ok || dec.Alias != "acct1" {
		t.Fatalf("untouched jitter Select = (%+v, %v), want acct1", dec, ok)
	}

	// RemainingFraction < 1.0 marks acct2 ticking even when ResetTime is within the 5m margin.
	fetched2 := now.Add(-time.Minute)
	quotas["acct2"] = GroupQuota{
		FetchedAt: fetched2,
		Weekly:    &BucketQuota{RemainingFraction: 0.99, ResetTime: timePtr(fetched2.Add(7*24*time.Hour - time.Minute))},
	}
	dec, ok = r.Select("", GroupGemini)
	if !ok || dec.Alias != "acct2" {
		t.Fatalf("consumed within margin Select = (%+v, %v), want acct2", dec, ok)
	}
}

func TestSmartOrderingExhaustedAndExpiredReset(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC))
	start := clk.Now()
	accounts := []store.AccountConfig{
		{Alias: "acct1", Email: "one@example.com", Enabled: true},
		{Alias: "acct2", Email: "two@example.com", Enabled: true},
	}

	quotas := map[string]GroupQuota{
		"acct1": {
			FetchedAt: start,
			Weekly:    &BucketQuota{RemainingFraction: 0.0, ResetTime: timePtr(start.Add(2 * time.Hour))},
		},
		"acct2": {
			FetchedAt: start,
			Weekly:    &BucketQuota{RemainingFraction: 1.0, ResetTime: timePtr(start.Add(7 * 24 * time.Hour))},
		},
	}

	r := New(accounts, clk.Now)
	r.SetQuotaLookup(func(alias string, group ModelGroup) (GroupQuota, bool) {
		q, ok := quotas[alias]
		return q, ok
	})

	dec, ok := r.Select("", GroupGemini)
	if !ok || dec.Alias != "acct2" {
		t.Fatalf("exhausted acct1 Select = (%+v, %v), want acct2", dec, ok)
	}

	// Past acct1's reset time, acct1 is neither exhausted nor ticking and wins by config order.
	clk.Advance(2*time.Hour + time.Second)
	dec, ok = r.Select("", GroupGemini)
	if !ok || dec.Alias != "acct1" {
		t.Fatalf("after reset expiry Select = (%+v, %v), want acct1", dec, ok)
	}

	// Threshold boundary: 0.01 on 5h bucket with future reset is also exhausted.
	now := clk.Now()
	quotas["acct1"] = GroupQuota{
		FetchedAt: now,
		FiveHour:  &BucketQuota{RemainingFraction: 0.01, ResetTime: timePtr(now.Add(30 * time.Minute))},
	}
	dec, ok = r.Select("", GroupGemini)
	if !ok || dec.Alias != "acct2" {
		t.Fatalf("5h exhausted acct1 Select = (%+v, %v), want acct2", dec, ok)
	}
}

func TestSmartOrderingPerGroupAndMissingQuota(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC))
	now := clk.Now()
	accounts := []store.AccountConfig{
		{Alias: "acct1", Email: "one@example.com", Enabled: true},
		{Alias: "acct2", Email: "two@example.com", Enabled: true},
		{Alias: "acct3", Email: "three@example.com", Enabled: true},
	}
	quotas := map[string]map[ModelGroup]GroupQuota{
		"acct1": {
			GroupGemini: {
				FetchedAt: now,
				Weekly:    &BucketQuota{RemainingFraction: 1.0, ResetTime: timePtr(now.Add(7 * 24 * time.Hour))},
			},
			Group3P: {
				FetchedAt: now,
				Weekly:    &BucketQuota{RemainingFraction: 0.5, ResetTime: timePtr(now.Add(6 * time.Hour))},
			},
		},
		"acct2": {
			GroupGemini: {
				FetchedAt: now,
				Weekly:    &BucketQuota{RemainingFraction: 0.8, ResetTime: timePtr(now.Add(24 * time.Hour))},
			},
			Group3P: {
				FetchedAt: now,
				Weekly:    &BucketQuota{RemainingFraction: 0.0, ResetTime: nil},
				FiveHour:  &BucketQuota{RemainingFraction: 0.0, ResetTime: nil},
			},
		},
	}

	r := New(accounts, clk.Now)
	r.SetQuotaLookup(func(alias string, group ModelGroup) (GroupQuota, bool) {
		byGroup, ok := quotas[alias]
		if !ok {
			return GroupQuota{}, false
		}
		q, ok := byGroup[group]
		return q, ok
	})

	decGem, ok := r.Select("", GroupGemini)
	if !ok || decGem.Alias != "acct2" {
		t.Fatalf("Select(GroupGemini) = (%+v, %v), want acct2", decGem, ok)
	}
	dec3P, ok := r.Select("", Group3P)
	if !ok || dec3P.Alias != "acct1" {
		t.Fatalf("Select(Group3P) = (%+v, %v), want acct1", dec3P, ok)
	}

	// Missing quota (acct3) ranks ahead of a cached-exhausted account even if exhausted appears earlier.
	quotas["acct1"][GroupGemini] = GroupQuota{
		FetchedAt: now,
		Weekly:    &BucketQuota{RemainingFraction: 0.0, ResetTime: timePtr(now.Add(3 * time.Hour))},
	}
	quotas["acct2"][GroupGemini] = GroupQuota{
		FetchedAt: now,
		Weekly:    &BucketQuota{RemainingFraction: 0.0, ResetTime: timePtr(now.Add(2 * time.Hour))},
	}
	decGem, ok = r.Select("", GroupGemini)
	if !ok || decGem.Alias != "acct3" {
		t.Fatalf("Select(GroupGemini) with acct1/acct2 exhausted = (%+v, %v), want acct3", decGem, ok)
	}
}

func TestSmartOrderingPreservesPinsAndManualOverrideLifecycle(t *testing.T) {
	newSetup := func() (*fakeClock, *Router, map[string]GroupQuota) {
		clk := newFakeClock(time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC))
		now := clk.Now()
		accounts := []store.AccountConfig{
			{Alias: "acct1", Email: "one@example.com", Enabled: true},
			{Alias: "acct2", Email: "two@example.com", Enabled: true},
		}
		quotas := map[string]GroupQuota{
			"acct1": {
				FetchedAt: now,
				Weekly:    &BucketQuota{RemainingFraction: 1.0, ResetTime: timePtr(now.Add(7 * 24 * time.Hour))},
			},
			"acct2": {
				FetchedAt: now,
				Weekly:    &BucketQuota{RemainingFraction: 0.5, ResetTime: timePtr(now.Add(6 * time.Hour))},
			},
		}
		r := New(accounts, clk.Now)
		r.SetQuotaLookup(func(alias string, group ModelGroup) (GroupQuota, bool) {
			q, ok := quotas[alias]
			return q, ok
		})
		return clk, r, quotas
	}

	t.Run("pin_stays_even_when_other_account_has_sooner_reset", func(t *testing.T) {
		_, r, quotas := newSetup()
		// Start with no quota lookup so conv-pin pins to acct1, then enable smart ranking.
		r.SetQuotaLookup(nil)
		if dec, ok := r.Select("conv-pin", GroupGemini); !ok || dec.Alias != "acct1" {
			t.Fatalf("initial Select = (%+v, %v), want acct1", dec, ok)
		}
		r.SetQuotaLookup(func(alias string, group ModelGroup) (GroupQuota, bool) {
			q, ok := quotas[alias]
			return q, ok
		})

		dec, ok := r.Select("conv-pin", GroupGemini)
		if !ok || dec.Alias != "acct1" || dec.Remap != nil {
			t.Fatalf("pinned Select = (%+v, %v), want acct1/nil", dec, ok)
		}
		// Unpinned request picks ticking acct2.
		fresh, ok := r.Select("", GroupGemini)
		if !ok || fresh.Alias != "acct2" {
			t.Fatalf("fresh Select = (%+v, %v), want acct2", fresh, ok)
		}
	})

	clearCases := []struct {
		name  string
		clear func(clk *fakeClock, r *Router)
	}{
		{
			name: "active_cooldown",
			clear: func(clk *fakeClock, r *Router) {
				// Expired cooldown must not clear manual override.
				r.MarkCooldown("acct1", GroupGemini, clk.Now().Add(-time.Second))
				if dec, ok := r.Select("", GroupGemini); !ok || dec.Alias != "acct1" {
					t.Fatalf("after expired cooldown Select = (%+v, %v), want acct1", dec, ok)
				}
				r.MarkCooldown("acct1", GroupGemini, clk.Now().Add(5*time.Minute))
				clk.Advance(6 * time.Minute)
			},
		},
		{
			name: "suspended",
			clear: func(_ *fakeClock, r *Router) {
				r.MarkSuspended("acct1")
				r.ClearSuspended("acct1")
			},
		},
		{
			name: "auth_error",
			clear: func(_ *fakeClock, r *Router) {
				r.MarkAuthError("acct1", true)
				r.MarkAuthError("acct1", false)
			},
		},
		{
			name: "update_accounts_disabled",
			clear: func(_ *fakeClock, r *Router) {
				r.UpdateAccounts([]store.AccountConfig{
					{Alias: "acct1", Email: "one@example.com", Enabled: false},
					{Alias: "acct2", Email: "two@example.com", Enabled: true},
				})
				r.UpdateAccounts([]store.AccountConfig{
					{Alias: "acct1", Email: "one@example.com", Enabled: true},
					{Alias: "acct2", Email: "two@example.com", Enabled: true},
				})
			},
		},
		{
			name: "update_accounts_removed",
			clear: func(_ *fakeClock, r *Router) {
				r.UpdateAccounts([]store.AccountConfig{
					{Alias: "acct2", Email: "two@example.com", Enabled: true},
				})
				r.UpdateAccounts([]store.AccountConfig{
					{Alias: "acct1", Email: "one@example.com", Enabled: true},
					{Alias: "acct2", Email: "two@example.com", Enabled: true},
				})
			},
		},
		{
			name: "explicit_clear",
			clear: func(_ *fakeClock, r *Router) {
				r.ClearManualOverride()
			},
		},
	}

	for _, tc := range clearCases {
		t.Run("override_cleared_by_"+tc.name, func(t *testing.T) {
			clk, r, _ := newSetup()

			// Before SwitchAll, ticking acct2 beats untouched acct1.
			if dec, ok := r.Select("", GroupGemini); !ok || dec.Alias != "acct2" {
				t.Fatalf("before SwitchAll Select = (%+v, %v), want acct2", dec, ok)
			}

			if _, _, err := r.SwitchAll("acct1"); err != nil {
				t.Fatalf("SwitchAll(acct1): %v", err)
			}
			if dec, ok := r.Select("", GroupGemini); !ok || dec.Alias != "acct1" {
				t.Fatalf("with manual override Select = (%+v, %v), want acct1", dec, ok)
			}

			tc.clear(clk, r)
			if dec, ok := r.Select("", GroupGemini); !ok || dec.Alias != "acct2" {
				t.Fatalf("after %s Select = (%+v, %v), want acct2", tc.name, dec, ok)
			}
		})
	}
}

func TestSmartOrderingSwitchAllPrevPrimaryAndPerGroupCooldown(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC))
	now := clk.Now()
	accounts := []store.AccountConfig{
		{Alias: "acct1", Email: "one@example.com", Enabled: true},
		{Alias: "acct2", Email: "two@example.com", Enabled: true},
	}
	quotas := map[string]GroupQuota{
		"acct1": {
			FetchedAt: now,
			Weekly:    &BucketQuota{RemainingFraction: 1.0, ResetTime: timePtr(now.Add(7 * 24 * time.Hour))},
		},
		"acct2": {
			FetchedAt: now,
			Weekly:    &BucketQuota{RemainingFraction: 0.6, ResetTime: timePtr(now.Add(12 * time.Hour))},
		},
	}

	r := New(accounts, clk.Now)
	r.SetQuotaLookup(func(alias string, group ModelGroup) (GroupQuota, bool) {
		q, ok := quotas[alias]
		return q, ok
	})

	// Before switch, smart ranking makes acct2 the active primary even though acct1 is index 0.
	prev, _, err := r.SwitchAll("acct1")
	if err != nil {
		t.Fatalf("SwitchAll(acct1): %v", err)
	}
	if prev != "acct2" {
		t.Fatalf("SwitchAll prevPrimary = %q, want %q", prev, "acct2")
	}

	// A 3p cooldown clears only the 3p manual override; gemini keeps acct1.
	r.MarkCooldown("acct1", Group3P, clk.Now().Add(10*time.Minute))
	if dec, ok := r.Select("", GroupGemini); !ok || dec.Alias != "acct1" {
		t.Fatalf("Select(GroupGemini) after 3p cooldown = (%+v, %v), want acct1", dec, ok)
	}
	if dec, ok := r.Select("", Group3P); !ok || dec.Alias != "acct2" {
		t.Fatalf("Select(Group3P) during 3p cooldown = (%+v, %v), want acct2", dec, ok)
	}

	// Even after the 3p cooldown expires, 3p stays on smart ordering while gemini keeps its override.
	clk.Advance(15 * time.Minute)
	if dec, ok := r.Select("", Group3P); !ok || dec.Alias != "acct2" {
		t.Fatalf("Select(Group3P) after 3p cooldown expiry = (%+v, %v), want acct2", dec, ok)
	}
	if dec, ok := r.Select("", GroupGemini); !ok || dec.Alias != "acct1" {
		t.Fatalf("Select(GroupGemini) after 3p cooldown expiry = (%+v, %v), want acct1", dec, ok)
	}
}

func TestSmartOrderingFailoverAndIneligiblePin(t *testing.T) {
	clk := newFakeClock(time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC))
	now := clk.Now()
	accounts := []store.AccountConfig{
		{Alias: "acct1", Email: "one@example.com", Enabled: true},
		{Alias: "acct2", Email: "two@example.com", Enabled: true},
		{Alias: "acct3", Email: "three@example.com", Enabled: true},
	}
	quotas := map[string]GroupQuota{
		"acct1": {
			FetchedAt: now,
			Weekly:    &BucketQuota{RemainingFraction: 0.4, ResetTime: timePtr(now.Add(6 * time.Hour))},
		},
		"acct2": {
			FetchedAt: now,
			Weekly:    &BucketQuota{RemainingFraction: 1.0, ResetTime: timePtr(now.Add(7 * 24 * time.Hour))},
		},
		"acct3": {
			FetchedAt: now,
			Weekly:    &BucketQuota{RemainingFraction: 0.8, ResetTime: timePtr(now.Add(24 * time.Hour))},
		},
	}

	r := New(accounts, clk.Now)
	r.SetQuotaLookup(func(alias string, group ModelGroup) (GroupQuota, bool) {
		q, ok := quotas[alias]
		return q, ok
	})

	// Initial selection picks acct1 (soonest weekly reset).
	dec1, ok := r.Select("conv-fo", GroupGemini)
	if !ok || dec1.Alias != "acct1" || dec1.Remap != nil {
		t.Fatalf("initial Select(conv-fo) = (%+v, %v), want acct1/nil", dec1, ok)
	}
	dec2, ok := r.Select("conv-pin", GroupGemini)
	if !ok || dec2.Alias != "acct1" || dec2.Remap != nil {
		t.Fatalf("initial Select(conv-pin) = (%+v, %v), want acct1/nil", dec2, ok)
	}

	// Failover from acct1 skips untouched acct2 (index 1) and picks ticking acct3 (index 2).
	fo, ok := r.Failover("conv-fo", "acct1", GroupGemini, clk.Now().Add(30*time.Minute))
	if !ok || fo.Alias != "acct3" || fo.Remap == nil {
		t.Fatalf("Failover(conv-fo) = (%+v, %v), want acct3 with remap", fo, ok)
	}

	// Existing pin on now-ineligible acct1 also moves to ticking acct3 (not acct2) with a fresh remap.
	moved, ok := r.Select("conv-pin", GroupGemini)
	if !ok || moved.Alias != "acct3" || moved.Remap == nil {
		t.Fatalf("Select(conv-pin) after acct1 cooldown = (%+v, %v), want acct3 with remap", moved, ok)
	}
}

func TestQuotaRecoveryLiftsCooldownEarly(t *testing.T) {
	start := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	weeklyReset := start.Add(72 * time.Hour)
	full := func(fetchedAt time.Time) GroupQuota {
		return GroupQuota{
			FetchedAt: fetchedAt,
			Weekly:    &BucketQuota{RemainingFraction: 1, ResetTime: &weeklyReset},
			FiveHour:  &BucketQuota{RemainingFraction: 1, ResetTime: timePtr(fetchedAt.Add(5 * time.Hour))},
		}
	}

	for _, tc := range []struct {
		name        string
		quota       func(fetchedAt time.Time) GroupQuota
		found       bool
		fetchedWait time.Duration
		wantCooling bool
	}{
		{"all buckets recovered", full, true, 10 * time.Minute, false},
		{"recovered exactly at minimum hold", full, true, 5 * time.Minute, false},
		{"summary fetched within minimum hold", full, true, 4 * time.Minute, true},
		{"summary older than cooldown", full, true, -time.Minute, true},
		{"weekly still exhausted", func(at time.Time) GroupQuota {
			q := full(at)
			q.Weekly.RemainingFraction = 0.01
			return q
		}, true, 10 * time.Minute, true},
		{"5h exhausted without reset time", func(at time.Time) GroupQuota {
			q := full(at)
			q.FiveHour = &BucketQuota{RemainingFraction: 0}
			return q
		}, true, 10 * time.Minute, true},
		{"no buckets", func(at time.Time) GroupQuota {
			return GroupQuota{FetchedAt: at}
		}, true, 10 * time.Minute, true},
		{"quota missing", full, false, 10 * time.Minute, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := newFakeClock(start)
			r := New([]store.AccountConfig{{Alias: "primary", Enabled: true}}, clock.Now)
			r.SetQuotaLookup(func(_ string, group ModelGroup) (GroupQuota, bool) {
				if group != GroupGemini {
					return GroupQuota{}, false
				}
				return tc.quota(start.Add(tc.fetchedWait)), tc.found
			})
			r.MarkCooldown("primary", GroupGemini, weeklyReset)
			r.MarkCooldown("primary", Group3P, weeklyReset)
			clock.Advance(11 * time.Minute)

			statuses, _ := r.Snapshot()
			if _, cooling := statuses[0].Cooldowns[GroupGemini]; cooling != tc.wantCooling {
				t.Errorf("Snapshot gemini cooling = %v, want %v", cooling, tc.wantCooling)
			}
			if _, cooling := statuses[0].Cooldowns[Group3P]; !cooling {
				t.Error("Snapshot 3p cooldown was lifted without 3p quota evidence")
			}
			if _, ok := r.Select("", GroupGemini); ok == tc.wantCooling {
				t.Errorf("Select(gemini) ok = %v, want %v", ok, !tc.wantCooling)
			}
		})
	}
}

func TestRepeatedRateLimitRestartsCooldownMinimumHold(t *testing.T) {
	start := time.Date(2027, 1, 2, 12, 0, 0, 0, time.UTC)
	clock := newFakeClock(start)
	r := New([]store.AccountConfig{{Alias: "primary", Enabled: true}}, clock.Now)
	r.SetQuotaLookup(func(string, ModelGroup) (GroupQuota, bool) {
		return GroupQuota{
			FetchedAt: start.Add(10 * time.Minute),
			Weekly:    &BucketQuota{RemainingFraction: 1},
		}, true
	})

	r.MarkCooldown("primary", GroupGemini, start.Add(72*time.Hour))
	clock.Advance(8 * time.Minute)
	r.MarkCooldown("primary", GroupGemini, start.Add(72*time.Hour))
	clock.Advance(3 * time.Minute)

	if _, ok := r.Select("", GroupGemini); ok {
		t.Error("Select succeeded on a summary fetched 2m after the latest rate limit, want cooldown held")
	}
}
