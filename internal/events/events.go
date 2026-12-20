// Package events keeps a bounded history of the deck's scheduling decisions
// (why a model was refused, queued, or evicted; what a run measured) so the
// WebUI can show them. These lines used to exist only in journald, out of
// reach of the dashboard: a start that went to the queue left the UI with no
// hint at all.
package events

import (
	"fmt"
	"strings"
	"sync"
	"time"
)

// MaxEvents is how many decisions the ring remembers.
const MaxEvents = 500

// Event is one decision line.
type Event struct {
	Seq   int64     `json:"seq"`
	Time  time.Time `json:"time"`
	Kind  string    `json:"kind"` // sched | meas
	Entry string    `json:"entry,omitempty"`
	Text  string    `json:"text"`
}

// Ring is a concurrency-safe bounded event history with a monotonic sequence.
type Ring struct {
	mu  sync.Mutex
	evs []Event
	max int
	seq int64
}

func NewRing(max int) *Ring {
	if max <= 0 {
		max = MaxEvents
	}
	return &Ring{evs: make([]Event, 0, min(max, 64)), max: max}
}

// Add appends an event and returns it. The oldest events are dropped when
// the ring is full.
func (r *Ring) Add(kind, entry, format string, args ...any) Event {
	text := strings.TrimRight(fmt.Sprintf(format, args...), "\n")
	r.mu.Lock()
	defer r.mu.Unlock()
	r.seq++
	ev := Event{Seq: r.seq, Time: time.Now(), Kind: kind, Entry: entry, Text: text}
	r.evs = append(r.evs, ev)
	if len(r.evs) > r.max {
		r.evs = append([]Event(nil), r.evs[len(r.evs)-r.max:]...)
	}
	return ev
}

// Since returns the events with Seq > after, oldest first (after=0 returns
// the whole bounded history). Never nil, so the JSON is [].
func (r *Ring) Since(after int64) []Event {
	r.mu.Lock()
	defer r.mu.Unlock()
	out := make([]Event, 0, 8)
	for _, ev := range r.evs {
		if ev.Seq > after {
			out = append(out, ev)
		}
	}
	return out
}

// Latest returns the sequence number of the most recent event (0 when none).
func (r *Ring) Latest() int64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.seq
}

var defaultRing = NewRing(MaxEvents)

// RingRef returns the process-wide decision history (the /api/events feed).
func RingRef() *Ring { return defaultRing }

// Emit records a decision line and prints it to stdout (journald) in the
// same "[kind] text" format the scheduler has always used.
func Emit(kind, entry, format string, args ...any) {
	text := strings.TrimRight(fmt.Sprintf(format, args...), "\n")
	defaultRing.Add(kind, entry, "%s", text)
	fmt.Printf("[%s] %s\n", kind, text)
}
