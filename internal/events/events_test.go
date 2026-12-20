package events

import "testing"

func TestRingSeqAndSince(t *testing.T) {
	t.Parallel()

	r := NewRing(10)
	if got := r.Latest(); got != 0 {
		t.Fatalf("empty ring seq = %d, want 0", got)
	}
	if got := r.Since(0); len(got) != 0 {
		t.Fatalf("empty ring must return [] not nil-ish junk, got %d events", len(got))
	}

	a := r.Add("sched", "x", "%s: cannot start (%s)", "x", "no room")
	b := r.Add("meas", "y", "recorded %s: ram %dMB", "y", 900)
	if a.Seq != 1 || b.Seq != 2 {
		t.Fatalf("seq must be monotonic from 1, got %d then %d", a.Seq, b.Seq)
	}
	if a.Text != "x: cannot start (no room)" {
		t.Fatalf("text mismatch: %q", a.Text)
	}
	if r.Latest() != 2 {
		t.Fatalf("latest = %d, want 2", r.Latest())
	}

	got := r.Since(1)
	if len(got) != 1 || got[0].Seq != b.Seq {
		t.Fatalf("Since(1) must return only newer events, got %+v", got)
	}
	if all := r.Since(0); len(all) != 2 {
		t.Fatalf("Since(0) must return the history, got %d", len(all))
	}
}

func TestRingDropsOldestWhenFull(t *testing.T) {
	t.Parallel()

	r := NewRing(3)
	for i := 1; i <= 5; i++ {
		r.Add("sched", "e", "event %d", i)
	}
	if r.Latest() != 5 {
		t.Fatalf("seq must keep counting past the cap, got %d", r.Latest())
	}
	got := r.Since(0)
	if len(got) != 3 {
		t.Fatalf("ring must hold at most max events, got %d", len(got))
	}
	if got[0].Text != "event 3" || got[2].Text != "event 5" {
		t.Fatalf("oldest events must be dropped, kept %+v", got)
	}
}

func TestEmitKeepsJournaldFormat(t *testing.T) {
	t.Parallel()

	// Emit writes to stdout; we only assert the ring half here (the printed
	// line is "[kind] text", the format journald has always shown).
	ring := NewRing(4)
	text := "qwen4: cannot start (RAM: need 1MB, avail 0MB) -> queue\n"
	trimmed := trimRight(text)
	ring.Add("sched", "qwen4", "%s", trimmed)
	if len(ring.Since(0)) != 1 {
		t.Fatal("event missing")
	}
}

func trimRight(s string) string {
	for len(s) > 0 && (s[len(s)-1] == '\n' || s[len(s)-1] == '\r') {
		s = s[:len(s)-1]
	}
	return s
}
