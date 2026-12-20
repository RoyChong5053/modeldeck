package sched

import (
	"strings"
	"testing"
	"time"

	"modeldeck/internal/config"
	"modeldeck/internal/runtime"
)

func testScheduler() *Scheduler {
	return &Scheduler{cfg: &config.Config{Budgets: config.Budgets{
		VRAMReserveMB: 500,
		RAMReserveMB:  2500,
		MaxStarting:   2,
	}}}
}

// gpuOcc builds an idle running GPU occupant.
func gpuOcc(id string, e *config.Entry, vram int64) occupant {
	return occupant{id: id, kind: "running", idle: true, entry: e, vram: vram, ram: 512, last: time.Now().Add(-time.Hour)}
}

// The 2026-12-20 incident: an LLM entry with no declared VRAM (unknown, first
// run) must clear the way — every idle evictable GPU occupant is evicted —
// instead of seeing budget 0, evicting nobody and OOMing mid-load.
func TestUnknownGPURequestEvictsIdleGPUOccupants(t *testing.T) {
	t.Parallel()

	s := testScheduler()
	tts := &config.Entry{ID: "kokoro-tts-cuda", Tier: "secondary", Placement: "gpu",
		ManualRes: true, Resources: config.Resources{VRAMMB: 1200}}
	embed := &config.Entry{ID: "embed", Tier: "secondary", Placement: "gpu"}
	cpu := &config.Entry{ID: "cpu-thing", Placement: "cpu"}
	occ := []occupant{
		gpuOcc("kokoro-tts-cuda", tts, 1200),
		gpuOcc("embed", embed, 146),
		gpuOcc("cpu-thing", cpu, 0),
	}
	// Card mostly used by residents + desktop; after clearing the way there
	// is comfortably more than half of it free.
	gpu := runtime.GPUStats{OK: true, TotalMB: 8188, FreeMB: 6400, UsedMB: 1788}

	victims, ok, msg := s.planForLocked(&config.Entry{ID: "qwen4", Placement: "gpu"},
		occ, gpu, 30000, 32000, 0, 0)
	if !ok {
		t.Fatalf("unknown-VRAM request must be allowed to clear the way, got no_fit: %s", msg)
	}
	got := map[string]bool{}
	for _, v := range victims {
		got[v.id] = true
	}
	if !got["kokoro-tts-cuda"] || !got["embed"] {
		t.Fatalf("expected idle GPU occupants to be evicted, got %v", got)
	}
	if got["cpu-thing"] {
		t.Fatalf("CPU occupant must not be evicted for VRAM reasons")
	}
}

// Same incident, but the TTS entry is busy serving a request: it must NOT be
// evicted, while the idle embed still is.
func TestUnknownGPURequestSparesBusyOccupant(t *testing.T) {
	t.Parallel()

	s := testScheduler()
	tts := &config.Entry{ID: "kokoro-tts-cuda", Tier: "secondary", Placement: "gpu",
		ManualRes: true, Resources: config.Resources{VRAMMB: 1200}}
	embed := &config.Entry{ID: "embed", Tier: "secondary", Placement: "gpu"}
	busy := gpuOcc("kokoro-tts-cuda", tts, 1200)
	busy.idle = false
	occ := []occupant{busy, gpuOcc("embed", embed, 146)}
	gpu := runtime.GPUStats{OK: true, TotalMB: 8188, FreeMB: 6400, UsedMB: 1788}

	victims, ok, msg := s.planForLocked(&config.Entry{ID: "qwen4", Placement: "gpu"},
		occ, gpu, 30000, 32000, 0, 0)
	if !ok {
		t.Fatalf("expected start to proceed, got no_fit: %s", msg)
	}
	if len(victims) != 1 || victims[0].id != "embed" {
		t.Fatalf("expected only the idle embed to be evicted, got %+v", victims)
	}
}

// An unknown-VRAM GPU load on a card that is still tight after clearing the
// way must be refused rather than started into an OOM.
func TestUnknownGPURequestRefusedOnTightCard(t *testing.T) {
	t.Parallel()

	s := testScheduler()
	tts := &config.Entry{ID: "kokoro-tts-cuda", Tier: "secondary", Placement: "gpu",
		ManualRes: true, Resources: config.Resources{VRAMMB: 1200}}
	busy := gpuOcc("kokoro-tts-cuda", tts, 1200)
	busy.idle = false // busy: cannot be cleared
	occ := []occupant{busy}
	// Only ~900MB free: half the card is nowhere near available.
	gpu := runtime.GPUStats{OK: true, TotalMB: 8188, FreeMB: 900, UsedMB: 7288}

	_, ok, msg := s.planForLocked(&config.Entry{ID: "qwen4", Placement: "gpu"},
		occ, gpu, 30000, 32000, 0, 0)
	if ok {
		t.Fatal("unknown-VRAM load on a tight card must be refused, not started")
	}
	if !strings.Contains(msg, "unknown VRAM") {
		t.Fatalf("reason should mention unknown VRAM, got %q", msg)
	}
}

// The 2026-12-20 regression: the desktop session fits inside the reserve
// allowance, so the free-memory budget must not charge it a second time —
// qwen4 (learned 7214MB) has to start on a nearly empty 8188MB card.
func TestDesktopWithinReserveDoesNotDoubleCharge(t *testing.T) {
	t.Parallel()

	s := testScheduler()
	// ~488MB used by the desktop, nothing deck-managed running.
	gpu := runtime.GPUStats{OK: true, TotalMB: 8188, FreeMB: 7700, UsedMB: 488}
	qwen4 := &config.Entry{ID: "qwen4", Placement: "gpu"} // learned 7214

	if _, ok, msg := s.planForLocked(qwen4, nil, gpu, 30000, 32000, 7214, 0); !ok {
		t.Fatalf("desktop within reserve must not block the model: %s", msg)
	}
}

// The driver keeps a gap between total and used+free (e.g. 8188 total,
// 497 used, 7353 free: 338MB reserved). That gap is not external usage and
// must not eat into the reserve allowance, otherwise a 7214MB model that
// previously ran is refused on an empty card.
func TestDriverReservedGapIsNotExternalUsage(t *testing.T) {
	t.Parallel()

	s := testScheduler()
	// Actual numbers from the RTX 4060 Laptop with the desktop idle.
	gpu := runtime.GPUStats{OK: true, TotalMB: 8188, FreeMB: 7353, UsedMB: 497}
	qwen4 := &config.Entry{ID: "qwen4", Placement: "gpu"} // learned 7214

	if _, ok, msg := s.planForLocked(qwen4, nil, gpu, 24581, 27735, 7214, 18102); !ok {
		t.Fatalf("driver-reserved VRAM must not block a fitting model: %s", msg)
	}
}

// Usage beyond the reserve allowance eats into what is left for models: the
// per-process sum says "fits" (7166 + 100 ≤ 7688), but the card really only
// has 300MB free because something non-deck took 722MB.
func TestExternalOverageBeyondReserveRefuses(t *testing.T) {
	t.Parallel()

	s := testScheduler()
	llm := &config.Entry{ID: "qwen4", Placement: "gpu",
		ManualRes: true, Resources: config.Resources{VRAMMB: 7166}}
	occ := []occupant{gpuOcc("qwen4", llm, 7166)}
	// used 7888 = qwen4 7166 + 722MB of non-deck usage (> 500 reserve).
	gpu := runtime.GPUStats{OK: true, TotalMB: 8188, FreeMB: 300, UsedMB: 7888}
	rerank := &config.Entry{ID: "jina-rerank", Tier: "secondary", Placement: "gpu",
		ManualRes: true, Resources: config.Resources{VRAMMB: 100}}

	// avail = 300 - (722-500) = 78 < 100, and the resident primary cannot be
	// evicted by a secondary request: refuse instead of OOMing.
	if _, ok, _ := s.planForLocked(rerank, occ, gpu, 30000, 32000, 100, 100); ok {
		t.Fatal("external usage beyond the reserve must reduce availability")
	}
}

// When the card is tight but an idle secondary can make room, the budget
// evicts it and the start proceeds.
func TestFreeMemoryBudgetEvictsIdleSecondaryToFit(t *testing.T) {
	t.Parallel()

	s := testScheduler()
	llm := &config.Entry{ID: "qwen4", Placement: "gpu",
		ManualRes: true, Resources: config.Resources{VRAMMB: 7166}}
	embed := &config.Entry{ID: "embed", Tier: "secondary", Placement: "gpu",
		ManualRes: true, Resources: config.Resources{VRAMMB: 146}}
	occ := []occupant{
		gpuOcc("qwen4", llm, 7166),
		gpuOcc("embed", embed, 146),
	}
	// 1500MB free: a 1600MB request fits only after the embed is released.
	gpu := runtime.GPUStats{OK: true, TotalMB: 8188, FreeMB: 1500, UsedMB: 6688}
	newbie := &config.Entry{ID: "new-gpu", Placement: "gpu",
		ManualRes: true, Resources: config.Resources{VRAMMB: 1600}}

	victims, ok, msg := s.planForLocked(newbie, occ, gpu, 30000, 32000, 1600, 0)
	if !ok {
		t.Fatalf("expected eviction to make room, got no_fit: %s", msg)
	}
	if len(victims) != 1 || victims[0].id != "embed" {
		t.Fatalf("expected the idle embed to be evicted, got %+v", victims)
	}
}

// Legacy mode (no free-memory telemetry): the old total-minus-reserve vs
// resident-sum behaviour must be preserved.
func TestLegacyBudgetWithoutFreeTelemetry(t *testing.T) {
	t.Parallel()

	s := testScheduler()
	llm := &config.Entry{ID: "qwen4", Placement: "gpu",
		ManualRes: true, Resources: config.Resources{VRAMMB: 7166}}
	occ := []occupant{gpuOcc("qwen4", llm, 7166)}
	gpu := runtime.GPUStats{OK: true, TotalMB: 8188, FreeMB: 0, UsedMB: 7166} // FreeMB unknown
	newbie := &config.Entry{ID: "new-gpu", Tier: "secondary", Placement: "gpu",
		ManualRes: true, Resources: config.Resources{VRAMMB: 400}}

	// 7166 + 400 ≤ 8188-500 = 7688: fits without eviction.
	if _, ok, _ := s.planForLocked(newbie, occ, gpu, 30000, 32000, 400, 0); !ok {
		t.Fatal("legacy budget: 7566 ≤ 7688 should fit")
	}
	big := &config.Entry{ID: "big-gpu", Tier: "secondary", Placement: "gpu",
		ManualRes: true, Resources: config.Resources{VRAMMB: 600}}
	// 7166 + 600 > 7688: does not fit, and a secondary request may not
	// evict the resident primary — must be refused.
	if _, ok, _ := s.planForLocked(big, occ, gpu, 30000, 32000, 600, 0); ok {
		t.Fatal("legacy budget: 7766 > 7688 should not fit")
	}
}

func TestCanEvictForBasics(t *testing.T) {
	t.Parallel()

	req := &config.Entry{ID: "llm"}
	idle := gpuOcc("tts", &config.Entry{ID: "tts", Tier: "secondary"}, 100)
	if !canEvictFor(req, idle) {
		t.Fatal("idle secondary should be evictable")
	}

	busy := idle
	busy.idle = false
	if canEvictFor(req, busy) {
		t.Fatal("busy occupant must not be evictable")
	}

	noEvict := false
	stuck := &config.Entry{ID: "stuck", Evictable: &noEvict}
	if canEvictFor(req, gpuOcc("stuck", stuck, 100)) {
		t.Fatal("evictable=false must block eviction")
	}

	together := &config.Entry{ID: "llm", TogetherWith: []string{"tts"}}
	if canEvictFor(together, idle) {
		t.Fatal("together_with must block eviction")
	}

	starting := idle
	starting.kind = "starting"
	if canEvictFor(req, starting) {
		t.Fatal("starting occupant must not be evictable")
	}
}

// entryVRAM priority: manual declaration beats the learned footprint, and
// the learned footprint beats the (possibly empty) static config value.
func TestEntryVRAMPriority(t *testing.T) {
	t.Parallel()

	plain := &config.Entry{ID: "x", Placement: "gpu"}
	rt := runtime.NewRuntime(plain, "")
	if got := entryVRAM(plain, rt, 7166); got != 7166 {
		t.Fatalf("learned footprint should be used when nothing else is known, got %d", got)
	}
	manual := &config.Entry{ID: "x", Placement: "gpu", ManualRes: true,
		Resources: config.Resources{VRAMMB: 9000}}
	if got := entryVRAM(manual, rt, 7166); got != 9000 {
		t.Fatalf("manual declaration must win over learned data, got %d", got)
	}
	declared := &config.Entry{ID: "x", Placement: "gpu",
		Resources: config.Resources{VRAMMB: 3000}}
	if got := entryVRAM(declared, rt, 7166); got != 7166 {
		t.Fatalf("learned data must win over static config value, got %d", got)
	}
	if got := entryVRAM(plain, nil, 0); got != 0 {
		t.Fatalf("unknown entry stays 0, got %d", got)
	}
}
