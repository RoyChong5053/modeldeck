package sched

import (
	"testing"
	"time"

	"modeldeck/internal/config"
)

func TestSecondaryCannotEvictPrimaryByDefault(t *testing.T) {
	t.Parallel()

	s := &Scheduler{}
	llm := &config.Entry{ID: "llm"}
	occ := []occupant{{id: "llm", kind: "running", idle: true, entry: llm, last: time.Now().Add(-time.Hour)}}

	tts := &config.Entry{ID: "tts", Tier: "secondary"}
	if got, ok := s.pickVictim(occ, map[string]bool{}, tts); ok {
		t.Fatalf("secondary evicted resident primary %q without idle limit", got.id)
	}
}

func TestSecondaryEvictsPrimaryOnlyAfterIdleLimit(t *testing.T) {
	t.Parallel()

	s := &Scheduler{}
	llm := &config.Entry{ID: "llm", EvictAfterIdleS: 3600}

	recent := []occupant{{id: "llm", kind: "running", idle: true, entry: llm, last: time.Now().Add(-time.Minute)}}
	tts := &config.Entry{ID: "tts", Tier: "secondary"}
	if got, ok := s.pickVictim(recent, map[string]bool{}, tts); ok {
		t.Fatalf("secondary evicted primary before idle limit: %q", got.id)
	}

	old := []occupant{{id: "llm", kind: "running", idle: true, entry: llm, last: time.Now().Add(-2 * time.Hour)}}
	if got, ok := s.pickVictim(old, map[string]bool{}, tts); !ok || got.id != "llm" {
		t.Fatalf("secondary should evict primary after idle limit, got %q ok=%v", got.id, ok)
	}
}

func TestPickVictimPrefersIdleSecondary(t *testing.T) {
	t.Parallel()

	s := &Scheduler{}
	llm := &config.Entry{ID: "llm"}
	tts := &config.Entry{ID: "tts", Tier: "secondary"}
	occ := []occupant{
		{id: "llm", kind: "running", idle: true, entry: llm, last: time.Now().Add(-time.Hour)},
		{id: "tts", kind: "running", idle: true, entry: tts, last: time.Now()},
	}
	primary := &config.Entry{ID: "new-primary"}
	if got, ok := s.pickVictim(occ, map[string]bool{}, primary); !ok || got.id != "tts" {
		t.Fatalf("primary should evict idle secondary first, got %q ok=%v", got.id, ok)
	}
}

func TestIdleLimitSeconds(t *testing.T) {
	t.Parallel()

	ttl := 120
	pinned := &config.Entry{ID: "llm", Pinned: true}
	if got := idleLimitSeconds(pinned, 300); got != 0 {
		t.Fatalf("pinned default idle limit = %d, want 0", got)
	}
	withLimit := &config.Entry{ID: "llm", Pinned: true, EvictAfterIdleS: 7200}
	if got := idleLimitSeconds(withLimit, 300); got != 7200 {
		t.Fatalf("explicit idle limit = %d, want 7200", got)
	}
	plain := &config.Entry{ID: "embed", TTL: &ttl}
	if got := idleLimitSeconds(plain, 300); got != 120 {
		t.Fatalf("plain idle limit = %d, want 120", got)
	}
}
