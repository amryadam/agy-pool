package oauth

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
)

const (
	testClientSuffix  = ".apps." + "googleusercontent.com"
	testSecretPrefix  = "GOCSPX" + "-"
	testClientID1     = "123456789012-abcdefghijklmnopqrstuvwx" + testClientSuffix
	testClientID2     = "987654321098-zyxwvutsrqponmlkjihgfedc" + testClientSuffix
	testClientSecret1 = testSecretPrefix + "0123456789abcdefghijklmnopqr"
	testClientSecret2 = testSecretPrefix + "zyxwvutsrqponmlkjihg98765432"
)

func TestExtractCandidatePairsContiguousStrings(t *testing.T) {
	t.Parallel()

	// Simulate Go binary contiguous string table where ASCII immediately follows GOCSPX- secret.
	blob := []byte(
		"\x00\xffrandom-header" +
			testClientID1 + "FOLLOWING_ASCII_TEXT" +
			testClientSecret1 + "NEXT_CONTIGUOUS_STRING_VALUE" +
			"\x00\x01" +
			testClientID2 +
			testClientSecret2 + "TRAILING_ASCII" +
			// Duplicate occurrence should be deduplicated.
			testClientID1 +
			testClientSecret1 + "ANOTHER_SUFFIX",
	)

	binPath := filepath.Join(t.TempDir(), "fake-agy")
	if err := os.WriteFile(binPath, blob, 0o600); err != nil {
		t.Fatalf("write fake binary: %v", err)
	}

	pairs, err := ExtractCandidatePairs(binPath)
	if err != nil {
		t.Fatalf("ExtractCandidatePairs() error = %v", err)
	}

	if len(pairs) != 4 {
		t.Fatalf("len(pairs) = %d, want 4; got %+v", len(pairs), pairs)
	}

	for i, p := range pairs {
		if len(p.ClientSecret) != 35 {
			t.Errorf("pairs[%d].ClientSecret length = %d, want 35 (%q)", i, len(p.ClientSecret), p.ClientSecret)
		}
	}

	want := map[Pair]bool{
		{ClientID: testClientID1, ClientSecret: testClientSecret1}: true,
		{ClientID: testClientID1, ClientSecret: testClientSecret2}: true,
		{ClientID: testClientID2, ClientSecret: testClientSecret1}: true,
		{ClientID: testClientID2, ClientSecret: testClientSecret2}: true,
	}
	for _, p := range pairs {
		if !want[p] {
			t.Errorf("unexpected pair: %+v", p)
		}
		delete(want, p)
	}
	if len(want) != 0 {
		t.Errorf("missing expected pairs: %+v", want)
	}
}

func TestFilterPairsByClientID(t *testing.T) {
	t.Parallel()

	pairs := []Pair{
		{ClientID: testClientID1, ClientSecret: testClientSecret1},
		{ClientID: testClientID1, ClientSecret: testClientSecret2},
		{ClientID: testClientID2, ClientSecret: testClientSecret1},
		{ClientID: testClientID2, ClientSecret: testClientSecret2},
	}

	t.Run("matching client ID returns only matching pairs", func(t *testing.T) {
		got := FilterPairsByClientID(pairs, testClientID2)
		if len(got) != 2 {
			t.Fatalf("len(got) = %d, want 2", len(got))
		}
		for _, p := range got {
			if p.ClientID != testClientID2 {
				t.Errorf("got ClientID %q, want %q", p.ClientID, testClientID2)
			}
		}
	})

	t.Run("empty client ID returns all pairs", func(t *testing.T) {
		got := FilterPairsByClientID(pairs, "")
		if len(got) != len(pairs) {
			t.Fatalf("len(got) = %d, want %d", len(got), len(pairs))
		}
	})

	t.Run("no match returns all pairs", func(t *testing.T) {
		got := FilterPairsByClientID(pairs, "000000000000-nomatchxxxxxxxxxxxxxxxxx"+testClientSuffix)
		if len(got) != len(pairs) {
			t.Fatalf("len(got) = %d, want %d", len(got), len(pairs))
		}
	})
}

func TestLookupTokenAudience(t *testing.T) {
	t.Parallel()

	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method != http.MethodGet {
			t.Errorf("method = %s, want GET", r.Method)
		}
		if got := r.URL.Query().Get("access_token"); got != "fake-access-token" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(map[string]string{
			"aud":   testClientID2,
			"email": "user@example.com",
		})
	}))
	defer srv.Close()

	aud, err := LookupTokenAudience(context.Background(), srv.URL, "fake-access-token", srv.Client())
	if err != nil {
		t.Fatalf("LookupTokenAudience() error = %v", err)
	}
	if aud != testClientID2 {
		t.Fatalf("aud = %q, want %q", aud, testClientID2)
	}

	if _, err := LookupTokenAudience(context.Background(), srv.URL, "wrong-token", srv.Client()); err == nil {
		t.Fatal("expected error for non-200 tokeninfo response, got nil")
	}
}

func TestResolveWorkingPairFindsValidAmongMultiple(t *testing.T) {
	t.Parallel()

	attempts := 0
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		attempts++
		if err := r.ParseForm(); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.FormValue("grant_type") != "refresh_token" || r.FormValue("refresh_token") != "fake-refresh-token" {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		if r.FormValue("client_id") == testClientID2 && r.FormValue("client_secret") == testClientSecret2 {
			w.Header().Set("Content-Type", "application/json")
			_ = json.NewEncoder(w).Encode(TokenResponse{
				AccessToken: "fresh-access-token",
				TokenType:   "Bearer",
				ExpiresIn:   3600,
			})
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_ = json.NewEncoder(w).Encode(map[string]string{"error": "invalid_client"})
	}))
	defer srv.Close()

	pairs := []Pair{
		{ClientID: testClientID1, ClientSecret: testClientSecret1},
		{ClientID: testClientID1, ClientSecret: testClientSecret2},
		{ClientID: testClientID2, ClientSecret: testClientSecret2},
	}

	gotPair, gotResp, err := ResolveWorkingPair(context.Background(), srv.URL, pairs, "fake-refresh-token", srv.Client())
	if err != nil {
		t.Fatalf("ResolveWorkingPair() error = %v", err)
	}
	if gotPair.ClientID != testClientID2 || gotPair.ClientSecret != testClientSecret2 {
		t.Fatalf("got pair %+v, want {%s %s}", gotPair, testClientID2, testClientSecret2)
	}
	if gotResp.AccessToken != "fresh-access-token" || gotResp.ExpiresIn != 3600 {
		t.Fatalf("got token response %+v, want fresh-access-token/3600", gotResp)
	}
	if attempts != 3 {
		t.Fatalf("attempts = %d, want 3", attempts)
	}
}
