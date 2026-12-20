package sched

import (
	"testing"

	"modeldeck/internal/config"
	"modeldeck/internal/runtime"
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

func TestManualResourcesOverrideRuntimeMeasurements(t *testing.T) {
	t.Parallel()

	e := &config.Entry{
		ID:        "manual-gpu",
		ManualRes: true,
		Resources: config.Resources{VRAMMB: 1200, RAMMB: 1400},
		Placement: "gpu",
	}
	rt := runtime.NewRuntime(e, "")
	if got := entryVRAM(e, rt, 0); got != 1200 {
		t.Fatalf("entryVRAM = %d, want 1200", got)
	}
	if got := entryRAM(e, rt, 0); got != 1400 {
		t.Fatalf("entryRAM = %d, want 1400", got)
	}
	if got := liveVRAM(rt); got != 1200 {
		t.Fatalf("liveVRAM = %d, want 1200", got)
	}
	if got := liveRAM(rt); got != 1400 {
		t.Fatalf("liveRAM = %d, want 1400", got)
	}
}
