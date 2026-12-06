// Package events records structured pool switch, cooldown, and account
// lifecycle events to a bounded ring buffer and a logfmt output stream.
package events

import (
	"io"
	"strconv"
	"strings"
	"sync"
	"time"
)

const defaultCap = 50

// Event represents one structured daemon event emitted for failovers,
// cooldowns, manual switches, token refreshes, or account state changes.
type Event struct {
	Timestamp time.Time `json:"timestamp"`
	Type      string    `json:"type"`
	From      string    `json:"from,omitempty"`
	To        string    `json:"to,omitempty"`
	Alias     string    `json:"alias,omitempty"`
	Group     string    `json:"group,omitempty"`
	Reason    string    `json:"reason,omitempty"`
	ResetTime string    `json:"reset_time,omitempty"`
	PinsMoved int       `json:"pins_moved,omitempty"`
}

// Log maintains a thread-safe bounded ring buffer of recent events and
// optionally mirrors each recorded event as a single logfmt line.
//
// Locking: mu serializes ring buffer updates, reads, and writes to w.
type Log struct {
	mu    sync.Mutex
	w     io.Writer
	now   func() time.Time
	buf   []Event
	next  int
	count int
}

// NewLog creates a Log that writes logfmt lines to w (when non-nil) and
// retains at most cap events in memory.
// Non-positive cap defaults to 50; nil now defaults to time.Now.
func NewLog(w io.Writer, cap int, now func() time.Time) *Log {
	if cap <= 0 {
		cap = defaultCap
	}
	if now == nil {
		now = time.Now
	}
	return &Log{
		w:   w,
		now: now,
		buf: make([]Event, cap),
	}
}

// Record stamps Timestamp in UTC when zero, appends ev to the ring buffer,
// and writes a single logfmt line to the configured writer when non-nil.
func (l *Log) Record(ev Event) {
	if l == nil {
		return
	}
	if ev.Timestamp.IsZero() {
		ev.Timestamp = l.now().UTC()
	} else {
		ev.Timestamp = ev.Timestamp.UTC()
	}

	line := formatLogfmt(ev)

	l.mu.Lock()
	l.buf[l.next] = ev
	l.next = (l.next + 1) % len(l.buf)
	if l.count < len(l.buf) {
		l.count++
	}
	if l.w != nil {
		_, _ = io.WriteString(l.w, line)
	}
	l.mu.Unlock()
}

// Recent returns up to limit buffered events ordered newest first.
// Non-positive limit returns all buffered events.
func (l *Log) Recent(limit int) []Event {
	if l == nil {
		return []Event{}
	}

	l.mu.Lock()
	defer l.mu.Unlock()

	n := l.count
	if limit > 0 && limit < n {
		n = limit
	}
	out := make([]Event, n)
	bufLen := len(l.buf)
	for i := 0; i < n; i++ {
		idx := (l.next - 1 - i + bufLen) % bufLen
		out[i] = l.buf[idx]
	}
	return out
}

// formatLogfmt renders ev as a single newline-terminated logfmt line.
//
// Examples: "429" -> reason=429; "403 TOS" -> reason="403 TOS".
func formatLogfmt(ev Event) string {
	var b strings.Builder
	b.WriteString("ts=")
	b.WriteString(ev.Timestamp.UTC().Format(time.RFC3339))
	b.WriteString(" event=")
	b.WriteString(formatLogfmtValue(ev.Type))

	appendField := func(key, val string) {
		if val == "" {
			return
		}
		b.WriteByte(' ')
		b.WriteString(key)
		b.WriteByte('=')
		b.WriteString(formatLogfmtValue(val))
	}

	appendField("from", ev.From)
	appendField("to", ev.To)
	appendField("alias", ev.Alias)
	appendField("group", ev.Group)
	appendField("reason", ev.Reason)
	appendField("reset", ev.ResetTime)
	if ev.PinsMoved > 0 {
		b.WriteString(" pins_moved=")
		b.WriteString(strconv.Itoa(ev.PinsMoved))
	}
	b.WriteByte('\n')
	return b.String()
}

func formatLogfmtValue(s string) string {
	if s == "" {
		return `""`
	}
	for _, r := range s {
		if r <= ' ' || r == '"' || r == '=' || r == '\\' {
			return strconv.Quote(s)
		}
	}
	return s
}
