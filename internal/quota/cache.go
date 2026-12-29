package quota

import (
	"strings"
	"sync"
	"time"

	"github.com/amryadam/agy-pool/internal/router"
)

// BucketSnapshot holds the remaining fraction and optional reset time for one
// Cloud Code quota bucket (such as gemini-5h or 3p-weekly).
type BucketSnapshot struct {
	BucketID          string     `json:"bucket_id"`
	Window            string     `json:"window"`
	RemainingFraction float64    `json:"remaining_fraction"`
	ResetTime         *time.Time `json:"reset_time,omitempty"`
}

// AccountQuota holds the most recently fetched quota buckets for one account.
type AccountQuota struct {
	FetchedAt time.Time        `json:"fetched_at"`
	Buckets   []BucketSnapshot `json:"buckets"`
}

// Cache stores per-account AccountQuota snapshots in memory for lock-free
// admin status reads and refresh throttling.
//
// Locking: mu guards entries and lastRefresh; all reads and writes defensively
// clone BucketSnapshot slices and ResetTime pointers.
type Cache struct {
	mu          sync.RWMutex
	entries     map[string]AccountQuota
	lastRefresh time.Time
}

// NewCache creates an empty quota Cache.
func NewCache() *Cache {
	return &Cache{
		entries: make(map[string]AccountQuota),
	}
}

// Set stores a defensive copy of q for alias.
func (c *Cache) Set(alias string, q AccountQuota) {
	if c == nil || alias == "" {
		return
	}
	cloned := cloneAccountQuota(q)
	c.mu.Lock()
	c.entries[alias] = cloned
	c.mu.Unlock()
}

// Get returns a defensive copy of the cached quota for alias.
func (c *Cache) Get(alias string) (AccountQuota, bool) {
	if c == nil {
		return AccountQuota{}, false
	}
	c.mu.RLock()
	q, ok := c.entries[alias]
	c.mu.RUnlock()
	if !ok {
		return AccountQuota{}, false
	}
	return cloneAccountQuota(q), true
}

// Snapshot returns a defensive copy of all cached account quotas keyed by alias.
func (c *Cache) Snapshot() map[string]AccountQuota {
	if c == nil {
		return map[string]AccountQuota{}
	}
	c.mu.RLock()
	out := make(map[string]AccountQuota, len(c.entries))
	for alias, q := range c.entries {
		out[alias] = cloneAccountQuota(q)
	}
	c.mu.RUnlock()
	return out
}

// LastRefresh returns the timestamp recorded by the most recent MarkRefreshed call.
func (c *Cache) LastRefresh() time.Time {
	if c == nil {
		return time.Time{}
	}
	c.mu.RLock()
	t := c.lastRefresh
	c.mu.RUnlock()
	return t
}

// MarkRefreshed records the timestamp of a completed pool-wide quota refresh.
func (c *Cache) MarkRefreshed(t time.Time) {
	if c == nil {
		return
	}
	c.mu.Lock()
	c.lastRefresh = t.UTC()
	c.mu.Unlock()
}

// LookupGroupQuota returns the cached weekly and 5h buckets for (alias, group).
//
// Locking: acquires c.mu.RLock and clones ResetTime pointers so callers cannot
// mutate cached timestamps.
func (c *Cache) LookupGroupQuota(alias string, group router.ModelGroup) (router.GroupQuota, bool) {
	if c == nil || alias == "" {
		return router.GroupQuota{}, false
	}

	c.mu.RLock()
	q, ok := c.entries[alias]
	if !ok {
		c.mu.RUnlock()
		return router.GroupQuota{}, false
	}

	prefix := groupBucketPrefix(group)
	out := router.GroupQuota{
		FetchedAt: q.FetchedAt,
	}
	for _, b := range q.Buckets {
		bucketID := strings.ToLower(b.BucketID)
		if !strings.HasPrefix(bucketID, prefix) {
			continue
		}
		switch bucketWindow(b.Window, bucketID) {
		case "weekly":
			out.Weekly = cloneBucketQuota(b)
		case "5h":
			out.FiveHour = cloneBucketQuota(b)
		}
	}
	c.mu.RUnlock()

	if out.Weekly == nil && out.FiveHour == nil {
		return router.GroupQuota{}, false
	}
	return out, true
}

func bucketWindow(window, lowerBucketID string) string {
	win := strings.ToLower(strings.TrimSpace(window))
	if win != "" {
		return win
	}
	switch {
	case strings.HasSuffix(lowerBucketID, "-weekly"):
		return "weekly"
	case strings.HasSuffix(lowerBucketID, "-5h"):
		return "5h"
	default:
		return ""
	}
}

func cloneBucketQuota(b BucketSnapshot) *router.BucketQuota {
	var reset *time.Time
	if b.ResetTime != nil {
		ts := *b.ResetTime
		reset = &ts
	}
	return &router.BucketQuota{
		RemainingFraction: b.RemainingFraction,
		ResetTime:         reset,
	}
}

func cloneAccountQuota(q AccountQuota) AccountQuota {
	out := AccountQuota{
		FetchedAt: q.FetchedAt,
	}
	if q.Buckets != nil {
		out.Buckets = make([]BucketSnapshot, len(q.Buckets))
		for i, b := range q.Buckets {
			if b.ResetTime != nil {
				ts := *b.ResetTime
				b.ResetTime = &ts
			}
			out.Buckets[i] = b
		}
	}
	return out
}
