package quota_test

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/amryadam/agy-pool/internal/quota"
	"github.com/amryadam/agy-pool/internal/router"
)

func TestLookupResetTimeParsesExhaustedBucket(t *testing.T) {
	const (
		wantGeminiReset = "2026-12-13T07:13:14Z"
		want3PReset     = "2026-12-06T15:00:00Z"
		wantUserAgent   = "agy/1.2.3 (darwin; arm64)"
	)

	var (
		mu             sync.Mutex
		gotUserAgents  []string
		gotAuthHeaders []string
		gotPaths       []string
	)

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		gotUserAgents = append(gotUserAgents, r.Header.Get("User-Agent"))
		gotAuthHeaders = append(gotAuthHeaders, r.Header.Get("Authorization"))
		gotPaths = append(gotPaths, r.URL.Path)
		mu.Unlock()

		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]any{
			"groups": []map[string]any{
				{
					"buckets": []map[string]any{
						{
							"bucketId":          "gemini-5h",
							"window":            "5h",
							"remainingFraction": 0.5,
							"resetTime":         "2026-12-06T12:00:00Z",
						},
						{
							"bucketId":          "gemini-weekly",
							"window":            "weekly",
							"remainingFraction": 0.0,
							"resetTime":         wantGeminiReset,
						},
						{
							"bucketId":          "3p-5h",
							"window":            "5h",
							"remainingFraction": 0.01,
							"resetTime":         want3PReset,
						},
						{
							"bucketId":          "3p-weekly",
							"window":            "weekly",
							"remainingFraction": 1.0,
						},
					},
				},
			},
		})
	}))
	defer srv.Close()

	client := quota.NewClient(srv.URL, srv.Client())

	gotGemini := client.LookupResetTime(context.Background(), "acct-a", "tok-a", wantUserAgent, router.GroupGemini)
	wantGeminiTime, _ := time.Parse(time.RFC3339, wantGeminiReset)
	if !gotGemini.Equal(wantGeminiTime) {
		t.Fatalf("gemini reset time = %v, want %v", gotGemini, wantGeminiTime)
	}

	// Empty userAgent falls back to last seen User-Agent rather than a hardcoded version.
	got3P := client.LookupResetTime(context.Background(), "acct-a", "tok-a", "", router.Group3P)
	want3PTime, _ := time.Parse(time.RFC3339, want3PReset)
	if !got3P.Equal(want3PTime) {
		t.Fatalf("3p reset time = %v, want %v", got3P, want3PTime)
	}

	mu.Lock()
	defer mu.Unlock()
	if len(gotUserAgents) != 2 {
		t.Fatalf("expected 2 quota requests, got %d", len(gotUserAgents))
	}
	for i, ua := range gotUserAgents {
		if ua != wantUserAgent {
			t.Errorf("request[%d] User-Agent = %q, want %q", i, ua, wantUserAgent)
		}
	}
	for i, auth := range gotAuthHeaders {
		if auth != "Bearer tok-a" {
			t.Errorf("request[%d] Authorization = %q, want %q", i, auth, "Bearer tok-a")
		}
	}
	for i, p := range gotPaths {
		if p != "/v1internal:retrieveUserQuotaSummary" {
			t.Errorf("request[%d] path = %q, want /v1internal:retrieveUserQuotaSummary", i, p)
		}
	}
}

func TestLookupResetTimeFallsBackWhenOmittedOrError(t *testing.T) {
	t.Run("resetTime omitted", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			w.Header().Set("Content-Type", "application/json")
			_, _ = w.Write([]byte(`{"groups":[{"buckets":[{"bucketId":"gemini-5h","window":"5h","remainingFraction":0.0}]}]}`))
		}))
		defer srv.Close()

		client := quota.NewClient(srv.URL, srv.Client())
		before := time.Now()
		got := client.LookupResetTime(context.Background(), "acct-a", "tok-a", "agy/test", router.GroupGemini)
		after := time.Now()

		minExpected := before.Add(quota.DefaultFallbackCooldown - time.Second)
		maxExpected := after.Add(quota.DefaultFallbackCooldown + time.Second)
		if got.Before(minExpected) || got.After(maxExpected) {
			t.Fatalf("fallback reset time = %v, want within [%v, %v]", got, minExpected, maxExpected)
		}
	})

	t.Run("http 500 error", func(t *testing.T) {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Error(w, "internal error", http.StatusInternalServerError)
		}))
		defer srv.Close()

		client := quota.NewClient(srv.URL, srv.Client())
		before := time.Now()
		got := client.LookupResetTime(context.Background(), "acct-a", "tok-a", "agy/test", router.Group3P)
		after := time.Now()

		minExpected := before.Add(quota.DefaultFallbackCooldown - time.Second)
		maxExpected := after.Add(quota.DefaultFallbackCooldown + time.Second)
		if got.Before(minExpected) || got.After(maxExpected) {
			t.Fatalf("fallback reset time = %v, want within [%v, %v]", got, minExpected, maxExpected)
		}
	})
}

func TestLookupResetTimeCoalescesConcurrentCalls(t *testing.T) {
	const wantReset = "2026-12-10T10:00:00Z"

	var hits atomic.Int32
	started := make(chan struct{})
	release := make(chan struct{})

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if hits.Add(1) == 1 {
			close(started)
			<-release
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{"groups":[{"buckets":[{"bucketId":"3p-5h","remainingFraction":0.0,"resetTime":"` + wantReset + `"}]}]}`))
	}))
	defer srv.Close()

	client := quota.NewClient(srv.URL, srv.Client())

	const workers = 6
	results := make([]time.Time, workers)
	var wg sync.WaitGroup
	wg.Add(workers)
	for i := 0; i < workers; i++ {
		go func(idx int) {
			defer wg.Done()
			results[idx] = client.LookupResetTime(context.Background(), "acct-a", "tok-a", "agy/1.0", router.Group3P)
		}(i)
	}

	<-started
	// Give sibling goroutines time to attach to the in-flight call.
	time.Sleep(40 * time.Millisecond)
	close(release)
	wg.Wait()

	if gotHits := hits.Load(); gotHits != 1 {
		t.Fatalf("expected 1 coalesced HTTP call, got %d", gotHits)
	}

	wantTime, _ := time.Parse(time.RFC3339, wantReset)
	for i, got := range results {
		if !got.Equal(wantTime) {
			t.Errorf("worker[%d] reset time = %v, want %v", i, got, wantTime)
		}
	}
}

func TestFetchSummaryUpdatesCacheAndUsesObservedUserAgent(t *testing.T) {
	const (
		wantUA    = "antigravity/cli/1.2.3 (darwin; arm64; auth_method=consumer)"
		wantReset = "2026-12-06T12:13:14Z"
	)

	var gotUA string
	var gotAuth string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotUA = r.Header.Get("User-Agent")
		gotAuth = r.Header.Get("Authorization")
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"groups": [
				{
					"buckets": [
						{"bucketId": "gemini-5h", "window": "5h", "remainingFraction": 0.72, "resetTime": "` + wantReset + `"},
						{"bucketId": "3p-5h", "window": "5h", "remainingFraction": 1.0}
					]
				}
			]
		}`))
	}))
	defer srv.Close()

	cache := quota.NewCache()
	client := quota.NewClient(srv.URL, srv.Client())
	client.SetCache(cache)
	client.ObserveUserAgent(wantUA)
	// Empty observation must not clear the previously observed User-Agent.
	client.ObserveUserAgent("")

	summary, err := client.FetchSummary(context.Background(), "primary", "tok-1", "")
	if err != nil {
		t.Fatalf("FetchSummary error: %v", err)
	}
	if gotUA != wantUA {
		t.Errorf("User-Agent = %q, want %q", gotUA, wantUA)
	}
	if gotAuth != "Bearer tok-1" {
		t.Errorf("Authorization = %q, want Bearer tok-1", gotAuth)
	}
	if summary.FetchedAt.IsZero() {
		t.Error("FetchedAt is zero")
	}
	if len(summary.Buckets) != 2 {
		t.Fatalf("len(Buckets) = %d, want 2", len(summary.Buckets))
	}
	if summary.Buckets[0].BucketID != "gemini-5h" || summary.Buckets[0].RemainingFraction != 0.72 {
		t.Errorf("bucket[0] = %+v, want gemini-5h @ 0.72", summary.Buckets[0])
	}
	wantResetTime, _ := time.Parse(time.RFC3339, wantReset)
	if summary.Buckets[0].ResetTime == nil || !summary.Buckets[0].ResetTime.Equal(wantResetTime) {
		t.Errorf("bucket[0].ResetTime = %v, want %v", summary.Buckets[0].ResetTime, wantResetTime)
	}
	if summary.Buckets[1].ResetTime != nil {
		t.Errorf("bucket[1].ResetTime = %v, want nil", summary.Buckets[1].ResetTime)
	}

	cached, ok := cache.Get("primary")
	if !ok {
		t.Fatal("expected cache hit for primary")
	}
	if len(cached.Buckets) != 2 {
		t.Fatalf("cached len(Buckets) = %d, want 2", len(cached.Buckets))
	}
}

func TestLookupResetTimePopulatesAttachedCache(t *testing.T) {
	const wantReset = "2026-12-06T14:00:00Z"

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(`{
			"groups": [
				{
					"buckets": [
						{"bucketId": "gemini-5h", "window": "5h", "remainingFraction": 0.0, "resetTime": "` + wantReset + `"},
						{"bucketId": "3p-5h", "window": "5h", "remainingFraction": 0.85}
					]
				}
			]
		}`))
	}))
	defer srv.Close()

	cache := quota.NewCache()
	client := quota.NewClient(srv.URL, srv.Client())
	client.SetCache(cache)

	got := client.LookupResetTime(context.Background(), "primary", "tok-1", "agy/1.0", router.GroupGemini)
	wantTime, _ := time.Parse(time.RFC3339, wantReset)
	if !got.Equal(wantTime) {
		t.Fatalf("LookupResetTime = %v, want %v", got, wantTime)
	}

	cached, ok := cache.Get("primary")
	if !ok {
		t.Fatal("expected LookupResetTime to populate attached cache")
	}
	if len(cached.Buckets) != 2 {
		t.Fatalf("cached len(Buckets) = %d, want 2", len(cached.Buckets))
	}
	if cached.Buckets[1].BucketID != "3p-5h" || cached.Buckets[1].RemainingFraction != 0.85 {
		t.Errorf("cached bucket[1] = %+v, want 3p-5h @ 0.85", cached.Buckets[1])
	}
}

func TestFetchSummaryReturnsErrorOnHTTPFailureWithoutClobberingCache(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		http.Error(w, "service unavailable", http.StatusServiceUnavailable)
	}))
	defer srv.Close()

	cache := quota.NewCache()
	prev := quota.AccountQuota{
		FetchedAt: time.Date(2026, 12, 6, 11, 0, 0, 0, time.UTC),
		Buckets: []quota.BucketSnapshot{
			{BucketID: "gemini-5h", Window: "5h", RemainingFraction: 0.9},
		},
	}
	cache.Set("primary", prev)

	client := quota.NewClient(srv.URL, srv.Client())
	client.SetCache(cache)

	if _, err := client.FetchSummary(context.Background(), "primary", "tok-1", "agy/1.0"); err == nil {
		t.Fatal("expected error on HTTP 503, got nil")
	}
	cached, ok := cache.Get("primary")
	if !ok || len(cached.Buckets) != 1 || cached.Buckets[0].RemainingFraction != 0.9 {
		t.Fatalf("cache was unexpectedly modified on HTTP error: %+v (ok=%v)", cached, ok)
	}
}

func TestCacheDefensiveCloneAndConcurrency(t *testing.T) {
	cache := quota.NewCache()
	wantReset := time.Date(2026, 12, 6, 15, 0, 0, 0, time.UTC)
	resetCopy := wantReset
	orig := quota.AccountQuota{
		FetchedAt: time.Date(2026, 12, 6, 14, 0, 0, 0, time.UTC),
		Buckets: []quota.BucketSnapshot{
			{BucketID: "gemini-5h", Window: "5h", RemainingFraction: 0.5, ResetTime: &resetCopy},
		},
	}

	cache.Set("primary", orig)
	// Mutate caller's slice and pointer after Set.
	orig.Buckets[0].RemainingFraction = 0.0
	*orig.Buckets[0].ResetTime = wantReset.Add(time.Hour)

	got, ok := cache.Get("primary")
	if !ok {
		t.Fatal("expected primary in cache")
	}
	if got.Buckets[0].RemainingFraction != 0.5 {
		t.Fatalf("cached RemainingFraction mutated to %v, want 0.5", got.Buckets[0].RemainingFraction)
	}
	if !got.Buckets[0].ResetTime.Equal(wantReset) {
		t.Fatalf("cached ResetTime mutated to %v, want %v", got.Buckets[0].ResetTime, wantReset)
	}

	// Mutate returned snapshot and verify cache remains unchanged.
	snap := cache.Snapshot()
	snap["primary"].Buckets[0].RemainingFraction = 0.1
	got2, _ := cache.Get("primary")
	if got2.Buckets[0].RemainingFraction != 0.5 {
		t.Fatalf("snapshot mutation leaked into cache: %v", got2.Buckets[0].RemainingFraction)
	}

	refreshedAt := time.Date(2026, 12, 6, 14, 30, 0, 0, time.UTC)
	cache.MarkRefreshed(refreshedAt)
	if !cache.LastRefresh().Equal(refreshedAt) {
		t.Fatalf("LastRefresh = %v, want %v", cache.LastRefresh(), refreshedAt)
	}

	var wg sync.WaitGroup
	for i := 0; i < 6; i++ {
		wg.Add(2)
		go func() {
			defer wg.Done()
			cache.Set("primary", got2)
			cache.MarkRefreshed(refreshedAt)
		}()
		go func() {
			defer wg.Done()
			_, _ = cache.Get("primary")
			_ = cache.Snapshot()
			_ = cache.LastRefresh()
		}()
	}
	wg.Wait()
}

func TestCacheLookupGroupQuota(t *testing.T) {
	var nilCache *quota.Cache
	if got, ok := nilCache.LookupGroupQuota("a1", router.GroupGemini); ok || got != (router.GroupQuota{}) {
		t.Fatalf("nil cache LookupGroupQuota = (%+v, %v), want (zero, false)", got, ok)
	}

	cache := quota.NewCache()
	if got, ok := cache.LookupGroupQuota("missing", router.GroupGemini); ok || got != (router.GroupQuota{}) {
		t.Fatalf("missing alias LookupGroupQuota = (%+v, %v), want (zero, false)", got, ok)
	}

	fetchedAt := time.Date(2026, 12, 29, 10, 0, 0, 0, time.UTC)
	geminiWeeklyReset := time.Date(2027, 1, 5, 8, 0, 0, 0, time.UTC)
	gemini5hReset := time.Date(2026, 12, 29, 15, 0, 0, 0, time.UTC)

	cache.Set("a1", quota.AccountQuota{
		FetchedAt: fetchedAt,
		Buckets: []quota.BucketSnapshot{
			{
				BucketID:          "gemini-weekly",
				Window:            "weekly",
				RemainingFraction: 0.75,
				ResetTime:         &geminiWeeklyReset,
			},
			{
				BucketID:          "gemini-5h",
				Window:            "5h",
				RemainingFraction: 0.40,
				ResetTime:         &gemini5hReset,
			},
			{
				BucketID:          "3p-weekly",
				Window:            "weekly",
				RemainingFraction: 0.90,
				ResetTime:         nil,
			},
			{
				BucketID:          "3p-5h",
				Window:            "",
				RemainingFraction: 0.60,
				ResetTime:         nil,
			},
		},
	})

	geminiQuota, ok := cache.LookupGroupQuota("a1", router.GroupGemini)
	if !ok {
		t.Fatal("expected hit for a1/GroupGemini")
	}
	if !geminiQuota.FetchedAt.Equal(fetchedAt) {
		t.Fatalf("FetchedAt = %v, want %v", geminiQuota.FetchedAt, fetchedAt)
	}
	if geminiQuota.Weekly == nil || geminiQuota.Weekly.RemainingFraction != 0.75 {
		t.Fatalf("gemini Weekly = %+v, want RemainingFraction=0.75", geminiQuota.Weekly)
	}
	if geminiQuota.Weekly.ResetTime == nil || !geminiQuota.Weekly.ResetTime.Equal(geminiWeeklyReset) {
		t.Fatalf("gemini Weekly.ResetTime = %v, want %v", geminiQuota.Weekly.ResetTime, geminiWeeklyReset)
	}
	if geminiQuota.FiveHour == nil || geminiQuota.FiveHour.RemainingFraction != 0.40 {
		t.Fatalf("gemini FiveHour = %+v, want RemainingFraction=0.40", geminiQuota.FiveHour)
	}
	if geminiQuota.FiveHour.ResetTime == nil || !geminiQuota.FiveHour.ResetTime.Equal(gemini5hReset) {
		t.Fatalf("gemini FiveHour.ResetTime = %v, want %v", geminiQuota.FiveHour.ResetTime, gemini5hReset)
	}

	// Mutating returned ResetTime pointers must not mutate cached data.
	*geminiQuota.Weekly.ResetTime = geminiWeeklyReset.Add(24 * time.Hour)
	*geminiQuota.FiveHour.ResetTime = gemini5hReset.Add(time.Hour)

	geminiAgain, ok := cache.LookupGroupQuota("a1", router.GroupGemini)
	if !ok {
		t.Fatal("expected second hit for a1/GroupGemini")
	}
	if !geminiAgain.Weekly.ResetTime.Equal(geminiWeeklyReset) {
		t.Fatalf("cached Weekly.ResetTime mutated to %v, want %v", geminiAgain.Weekly.ResetTime, geminiWeeklyReset)
	}
	if !geminiAgain.FiveHour.ResetTime.Equal(gemini5hReset) {
		t.Fatalf("cached FiveHour.ResetTime mutated to %v, want %v", geminiAgain.FiveHour.ResetTime, gemini5hReset)
	}

	threePQuota, ok := cache.LookupGroupQuota("a1", router.Group3P)
	if !ok {
		t.Fatal("expected hit for a1/Group3P")
	}
	if !threePQuota.FetchedAt.Equal(fetchedAt) {
		t.Fatalf("3p FetchedAt = %v, want %v", threePQuota.FetchedAt, fetchedAt)
	}
	if threePQuota.Weekly == nil || threePQuota.Weekly.RemainingFraction != 0.90 || threePQuota.Weekly.ResetTime != nil {
		t.Fatalf("3p Weekly = %+v, want RemainingFraction=0.90 with nil ResetTime", threePQuota.Weekly)
	}
	if threePQuota.FiveHour == nil || threePQuota.FiveHour.RemainingFraction != 0.60 || threePQuota.FiveHour.ResetTime != nil {
		t.Fatalf("3p FiveHour = %+v, want RemainingFraction=0.60 with nil ResetTime", threePQuota.FiveHour)
	}

	cache.Set("gemini-only", quota.AccountQuota{
		FetchedAt: fetchedAt,
		Buckets: []quota.BucketSnapshot{
			{BucketID: "gemini-5h", Window: "5h", RemainingFraction: 0.50},
		},
	})
	if got, ok := cache.LookupGroupQuota("gemini-only", router.Group3P); ok || got != (router.GroupQuota{}) {
		t.Fatalf("absent group LookupGroupQuota = (%+v, %v), want (zero, false)", got, ok)
	}
}
