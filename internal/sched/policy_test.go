package sched

import (
	"testing"

	"modeldeck/internal/config"
)

func TestPickVictimRespectsEvictOthers(t *testing.T) {
	t.Parallel()

	s := &Scheduler{}
	victim := &config.Entry{ID: "llm"}
	occ := []occupant{{id: "llm", kind: "running", idle: true, entry: victim}}

	noEvict := false
	e := &config.Entry{ID: "tts", EvictOthers: &noEvict}
	if got, ok := s.pickVictim(occ, map[string]bool{}, e); ok {
		t.Fatalf("expected no victim when evict_others=false, got %q", got.id)
	}

	e.EvictOthers = nil
	if got, ok := s.pickVictim(occ, map[string]bool{}, e); !ok || got.id != "llm" {
		t.Fatalf("expected llm victim by default, got %q ok=%v", got.id, ok)
	}
}
