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
