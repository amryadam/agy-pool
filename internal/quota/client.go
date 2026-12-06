// Package quota queries Cloud Code user quota summaries to determine
// per-(account, model_group) cooldown reset times on rate-limit failover.
package quota

import (
	"bytes"
	"context"
	"encoding/json"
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
// Locking: mu guards inflight and lastUserAgent; never held across network I/O.
type Client struct {
	baseURL    string
	httpClient *http.Client
	now        func() time.Time

	mu            sync.Mutex
	inflight      map[flightKey]*inflightLookup
	lastUserAgent string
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

// LookupResetTime returns the reset timestamp for an exhausted quota bucket
// matching (alias, group), falling back to now + DefaultFallbackCooldown on
// error or missing resetTime.
//
// Guarantees: concurrent calls for the same (alias, group) execute at most one
// upstream HTTP request; the triggering User-Agent is forwarded verbatim (or
// falls back to the last observed User-Agent, never a hardcoded version).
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
			call.resetTime = c.fetchResetTime(lookupCtx, accessToken, ua, group)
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
	c.mu.Lock()
	defer c.mu.Unlock()
	if userAgent != "" {
		c.lastUserAgent = userAgent
		return userAgent
	}
	return c.lastUserAgent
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
	accessToken, userAgent string,
	group router.ModelGroup,
) time.Time {
	fallback := c.now().Add(DefaultFallbackCooldown)

	// 1. Build POST request with bearer token and copied User-Agent.
	req, err := http.NewRequestWithContext(
		ctx,
		http.MethodPost,
		c.baseURL+quotaSummaryPath,
		bytes.NewReader([]byte("{}")),
	)
	if err != nil {
		return fallback
	}
	req.Header.Set("Authorization", "Bearer "+accessToken)
	req.Header.Set("Content-Type", "application/json")
	if userAgent != "" {
		req.Header.Set("User-Agent", userAgent)
	}

	// 2. Execute request and read bounded JSON body.
	resp, err := c.httpClient.Do(req)
	if err != nil {
		return fallback
	}
	defer resp.Body.Close()

	if resp.StatusCode != http.StatusOK {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, maxResponseBodyBytes))
		return fallback
	}

	body, err := io.ReadAll(io.LimitReader(resp.Body, maxResponseBodyBytes))
	if err != nil {
		return fallback
	}

	// 3. Parse exhausted buckets matching group and return latest resetTime.
	if resetTime, ok := parseExhaustedResetTime(body, group); ok {
		return resetTime
	}
	return fallback
}

// parseExhaustedResetTime extracts the latest resetTime among buckets matching
// group whose remainingFraction is at most exhaustedThreshold (0.01).
//
// Examples: GroupGemini matches "gemini-5h"/"gemini-weekly"; Group3P matches "3p-5h"/"3p-weekly".
func parseExhaustedResetTime(body []byte, group router.ModelGroup) (time.Time, bool) {
	var summary quotaSummaryResponse
	if err := json.Unmarshal(body, &summary); err != nil {
		return time.Time{}, false
	}

	prefix := groupBucketPrefix(group)
	var latest time.Time
	for _, g := range summary.Groups {
		for _, b := range g.Buckets {
			if !strings.HasPrefix(strings.ToLower(b.BucketID), prefix) {
				continue
			}
			if b.RemainingFraction > exhaustedThreshold || b.ResetTime == "" {
				continue
			}
			ts, err := time.Parse(time.RFC3339Nano, b.ResetTime)
			if err != nil {
				continue
			}
			if ts.After(latest) {
				latest = ts
			}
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
