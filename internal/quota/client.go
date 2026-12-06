// Package quota queries Cloud Code user quota summaries to determine
// per-(account, model_group) cooldown reset times on rate-limit failover.
package quota

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"strings"
	"sync"
	"time"

	"github.com/amryadam/agy-pool/internal/router"
)

const (
	// DefaultBaseURL is the Cloud Code endpoint hosting retrieveUserQuotaSummary.
	DefaultBaseURL = "https://daily-cloudcode-pa.googleapis.com"

	// DefaultFallbackCooldown is used when resetTime is omitted or lookup fails.
	DefaultFallbackCooldown = 5 * time.Minute

	quotaSummaryPath     = "/v1internal:retrieveUserQuotaSummary"
	lookupTimeout        = 10 * time.Second
	exhaustedThreshold   = 0.01
	maxResponseBodyBytes = 1 << 20
)

type flightKey struct {
	alias string
	group router.ModelGroup
}

type inflightLookup struct {
	done      chan struct{}
	resetTime time.Time
}

// Client queries Cloud Code quota summaries with per-(alias, group)
// singleflight coalescing so concurrent 429s share one upstream lookup.
//
//     LookupResetTime(alias, group)
//       -> coalesce on (alias, group) singleflight map
//       -> POST /v1internal:retrieveUserQuotaSummary
//            |-- matching exhausted bucket with resetTime -> resetTime
//            +-- omitted resetTime or HTTP/parse error    -> now + 5m
//
// Locking: mu guards inflight, lastUserAgent, and cache; never held across network I/O.
type Client struct {
	baseURL    string
	httpClient *http.Client
	now        func() time.Time

	mu            sync.Mutex
	inflight      map[flightKey]*inflightLookup
	lastUserAgent string
	cache         *Cache
}

// NewClient constructs a quota Client targeting baseURL.
// Empty baseURL defaults to DefaultBaseURL; nil httpClient defaults to http.DefaultClient.
func NewClient(baseURL string, httpClient *http.Client) *Client {
	baseURL = strings.TrimRight(strings.TrimSpace(baseURL), "/")
	if baseURL == "" {
		baseURL = DefaultBaseURL
	}
	if httpClient == nil {
		httpClient = http.DefaultClient
	}
	return &Client{
		baseURL:    baseURL,
		httpClient: httpClient,
		now:        time.Now,
		inflight:   make(map[flightKey]*inflightLookup),
	}
}

// ObserveUserAgent records a non-empty User-Agent for subsequent quota requests
// that do not pass an explicit per-request User-Agent.
func (c *Client) ObserveUserAgent(ua string) {
	ua = strings.TrimSpace(ua)
	if ua == "" {
		return
	}
	c.mu.Lock()
	c.lastUserAgent = ua
	c.mu.Unlock()
}

// SetCache attaches an optional Cache updated whenever a quota summary succeeds.
func (c *Client) SetCache(cache *Cache) {
	c.mu.Lock()
	c.cache = cache
	c.mu.Unlock()
}

// FetchSummary queries Cloud Code for alias's full bucket summary, updates the
// attached cache when present, and returns the parsed AccountQuota.
func (c *Client) FetchSummary(
	ctx context.Context,
	alias, accessToken, userAgent string,
) (AccountQuota, error) {
	ua := c.resolveUserAgent(userAgent)
	return c.fetchSummaryWithUA(ctx, alias, accessToken, ua)
}

// LookupResetTime returns the reset timestamp for an exhausted quota bucket
// matching (alias, group), falling back to now + DefaultFallbackCooldown on
// error or missing resetTime.
//
// Guarantees: concurrent calls for the same (alias, group) execute at most one
// upstream HTTP request; successful responses also refresh the attached cache;
// the triggering User-Agent is forwarded verbatim (or falls back to the last
// observed User-Agent, never a hardcoded version).
func (c *Client) LookupResetTime(
	ctx context.Context,
	alias, accessToken, userAgent string,
	group router.ModelGroup,
) time.Time {
	ua := c.resolveUserAgent(userAgent)
	key := flightKey{alias: alias, group: group}

	c.mu.Lock()
	call, ok := c.inflight[key]
	if !ok {
		call = &inflightLookup{done: make(chan struct{})}
		c.inflight[key] = call
		lookupCtx, cancel := context.WithTimeout(context.WithoutCancel(ctx), lookupTimeout)
		go func() {
			defer func() {
				cancel()
				c.mu.Lock()
				delete(c.inflight, key)
				c.mu.Unlock()
				close(call.done)
			}()
			call.resetTime = c.fetchResetTime(lookupCtx, alias, accessToken, ua, group)
		}()
	}
	c.mu.Unlock()

	select {
	case <-call.done:
		return call.resetTime
	case <-ctx.Done():
		return c.now().Add(DefaultFallbackCooldown)
	}
}

func (c *Client) resolveUserAgent(userAgent string) string {
	userAgent = strings.TrimSpace(userAgent)
	c.mu.Lock()
	defer c.mu.Unlock()
	if userAgent != "" {
		c.lastUserAgent = userAgent
		return userAgent
	}
	return c.lastUserAgent
}

func (c *Client) getCache() *Cache {
	c.mu.Lock()
	cache := c.cache
	c.mu.Unlock()
	return cache
}

type quotaSummaryResponse struct {
	Groups []struct {
		Buckets []struct {
			BucketID          string  `json:"bucketId"`
			Window            string  `json:"window"`
			ResetTime         string  `json:"resetTime"`
			RemainingFraction float64 `json:"remainingFraction"`
		} `json:"buckets"`
	} `json:"groups"`
}

func (c *Client) fetchResetTime(
	ctx context.Context,
	alias, accessToken, userAgent string,
	group router.ModelGroup,
) time.Time {
	fallback := c.now().Add(DefaultFallbackCooldown)

	summary, err := c.fetchSummaryWithUA(ctx, alias, accessToken, userAgent)
	if err != nil {
		return fallback
	}
	if resetTime, ok := extractExhaustedResetTime(summary, group); ok {
		return resetTime
	}
	return fallback
}

func (c *Client) fetchSummaryWithUA(
	ctx context.Context,
	alias, accessToken, userAgent string,
) (AccountQuota, error) {
	// 1. Build POST request with bearer token and resolved User-Agent.
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		c.baseURL+quotaSummaryPath,
		bytes.NewReader([]byte("{}")),
	)
	if err != nil {
		return AccountQuota{}, err
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	if userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	}

	// 2. Execute request and read bounded JSON body.
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return AccountQuota{}, err
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBodyBytes))
		return AccountQuota{}, fmt.Errorf("quota summary HTTP %d", resp.StatusCode)
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	if err != nil {
		return AccountQuota{}, err
	}

	// 3. Parse buckets and refresh the attached cache when present.
	summary, err := parseAccountQuota(body, c.now().UTC())
	if err != nil {
		return AccountQuota{}, err
	}
	if cache := c.getCache(); cache != nil && alias != "" {
		cache.Set(alias, summary)
	}
	return summary, nil
}

func parseAccountQuota(body []byte, fetchedAt time.Time) (AccountQuota, error) {
	var raw quotaSummaryResponse
	if err := json.Unmarshal(body, &raw); err != nil {
		return AccountQuota{}, err
	}

	buckets := make([]BucketSnapshot, 0)
	for _, g := range raw.Groups {
		for _, b := range g.Buckets {
			snap := BucketSnapshot{
				BucketID:          b.BucketID,
				Window:            b.Window,
				RemainingFraction: b.RemainingFraction,
			}
			if b.ResetTime != "" {
				if ts, err := time.Parse(time.RFC3339Nano, b.ResetTime); err == nil {
					utc := ts.UTC()
					snap.ResetTime = &utc
				}
			}
			buckets = append(buckets, snap)
		}
	}
	return AccountQuota{
		FetchedAt: fetchedAt,
		Buckets:   buckets,
	}, nil
}

// extractExhaustedResetTime returns the latest resetTime among buckets matching
// group whose remainingFraction is at most exhaustedThreshold (0.01).
//
// Examples: GroupGemini matches "gemini-5h"/"gemini-weekly"; Group3P matches "3p-5h"/"3p-weekly".
func extractExhaustedResetTime(summary AccountQuota, group router.ModelGroup) (time.Time, bool) {
	prefix := groupBucketPrefix(group)
	var latest time.Time
	for _, b := range summary.Buckets {
		if !strings.HasPrefix(strings.ToLower(b.BucketID), prefix) {
			continue
		}
		if b.RemainingFraction > exhaustedThreshold || b.ResetTime == nil {
			continue
		}
		if b.ResetTime.After(latest) {
			latest = *b.ResetTime
		}
	}
	if latest.IsZero() {
		return time.Time{}, false
	}
	return latest, true
}

func groupBucketPrefix(group router.ModelGroup) string {
	if group == router.Group3P {
		return "3p-"
	}
	return "gemini-"
}
