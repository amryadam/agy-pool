package events_test

import (
	"bytes"
	"encoding/json"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/amryadam/agy-pool/internal/events"
)

func TestLogRecordWritesLogfmtAndStampsTimestamp(t *testing.T) {
	fixedNow := time.Date(2026, 12, 6, 11, 58, 32, 0, time.FixedZone("UTC+2", 2*3600))
	var buf bytes.Buffer

	log := events.NewLog(&buf, 0, func() time.Time { return fixedNow })
	log.Record(events.Event{
		Type:      "failover",
		From:      "primary",
		To:        "backup",
		Group:     "gemini",
		Reason:    "429",
		ResetTime: "2026-12-06T11:58:32Z",
		PinsMoved: 1,
	})

	wantLine := "ts=2026-12-06T09:58:32Z event=failover from=primary to=backup group=gemini reason=429 reset=2026-12-06T11:58:32Z pins_moved=1\n"
	if got := buf.String(); got != wantLine {
		t.Fatalf("logfmt output =\n%q\nwant:\n%q", got, wantLine)
	}

	recent := log.Recent(0)
	if len(recent) != 1 {
		t.Fatalf("len(Recent) = %d, want 1", len(recent))
	}
	if !recent[0].Timestamp.Equal(fixedNow.UTC()) {
		t.Errorf("timestamp = %v, want %v", recent[0].Timestamp, fixedNow.UTC())
	}
	if recent[0].Timestamp.Location() != time.UTC {
		t.Errorf("timestamp location = %v, want UTC", recent[0].Timestamp.Location())
	}
}

func TestLogQuotesLogfmtValuesWithSpaces(t *testing.T) {
	ts := time.Date(2026, 12, 6, 12, 0, 0, 0, time.UTC)
	var buf bytes.Buffer

	log := events.NewLog(&buf, 10, nil)
	log.Record(events.Event{
		Timestamp: ts,
		Type:      "suspended",
		Alias:     "backup",
		Reason:    "403 TOS violation",
	})

	want := "ts=2026-12-06T12:00:00Z event=suspended alias=backup reason=\"403 TOS violation\"\n"
	if got := buf.String(); got != want {
		t.Fatalf("logfmt output = %q, want %q", got, want)
	}
}

func TestLogRingBufferEvictsOldestAndReturnsNewestFirst(t *testing.T) {
	base := time.Date(2026, 12, 6, 10, 0, 0, 0, time.UTC)
	log := events.NewLog(nil, 3, nil)

	for i := 1; i <= 5; i++ {
		log.Record(events.Event{
			Timestamp: base.Add(time.Duration(i) * time.Minute),
			Type:      "manual_switch",
			To:        "acct-" + string(rune('0'+i)),
		})
	}

	all := log.Recent(0)
	if len(all) != 3 {
		t.Fatalf("len(Recent(0)) = %d, want 3", len(all))
	}
	wantOrder := []string{"acct-5", "acct-4", "acct-3"}
	for i, wantTo := range wantOrder {
		if all[i].To != wantTo {
			t.Errorf("all[%d].To = %q, want %q", i, all[i].To, wantTo)
		}
	}

	limited := log.Recent(2)
	if len(limited) != 2 {
		t.Fatalf("len(Recent(2)) = %d, want 2", len(limited))
	}
	if limited[0].To != "acct-5" || limited[1].To != "acct-4" {
		t.Errorf("limited = [%q, %q], want [acct-5, acct-4]", limited[0].To, limited[1].To)
	}
}

func TestLogDefaultCapacityIs50(t *testing.T) {
	log := events.NewLog(nil, -5, nil)
	for i := 0; i < 65; i++ {
		log.Record(events.Event{Type: "cooldown", Alias: "primary"})
	}
	if got := len(log.Recent(0)); got != 50 {
		t.Fatalf("len(Recent(0)) = %d, want 50", got)
	}
}

func TestEventJSONRoundTrip(t *testing.T) {
	ev := events.Event{
		Timestamp: time.Date(2026, 12, 6, 11, 58, 32, 0, time.UTC),
		Type:      "failover",
		From:      "primary",
		To:        "backup",
		Alias:     "backup",
		Group:     "gemini",
		Reason:    "429",
		ResetTime: "2026-12-06T12:13:14Z",
		PinsMoved: 2,
	}

	data, err := json.Marshal(ev)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}

	var decoded map[string]any
	if err := json.Unmarshal(data, &decoded); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}
	for _, key := range []string{"timestamp", "type", "from", "to", "alias", "group", "reason", "reset_time", "pins_moved"} {
		if _, ok := decoded[key]; !ok {
			t.Errorf("missing JSON key %q in %s", key, string(data))
		}
	}
}

func TestLogConcurrentRecordAndRecent(t *testing.T) {
	var buf bytes.Buffer
	log := events.NewLog(&buf, 20, nil)

	const goroutines = 8
	const perGoroutine = 25

	var wg sync.WaitGroup
	wg.Add(goroutines * 2)
	for g := 0; g < goroutines; g++ {
		go func() {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				log.Record(events.Event{
					Type:  "cooldown",
					Alias: "primary",
					Group: "gemini",
				})
			}
		}()
		go func() {
			defer wg.Done()
			for i := 0; i < perGoroutine; i++ {
				_ = log.Recent(10)
			}
		}()
	}
	wg.Wait()

	if got := len(log.Recent(0)); got != 20 {
		t.Fatalf("len(Recent(0)) = %d, want 20", got)
	}
	lines := strings.Split(strings.TrimSpace(buf.String()), "\n")
	if len(lines) != goroutines*perGoroutine {
		t.Fatalf("written lines = %d, want %d", len(lines), goroutines*perGoroutine)
	}
}
