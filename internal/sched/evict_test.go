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
		occ, gpu, 30000, 32000, 0, 0, false)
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
		occ, gpu, 30000, 32000, 0, 0, false)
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
		occ, gpu, 30000, 32000, 0, 0, false)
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

	if _, ok, msg := s.planForLocked(qwen4, nil, gpu, 30000, 32000, 7214, 0, false); !ok {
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

	if _, ok, msg := s.planForLocked(qwen4, nil, gpu, 24581, 27735, 7214, 18102, false); !ok {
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
	if _, ok, _ := s.planForLocked(rerank, occ, gpu, 30000, 32000, 100, 100, false); ok {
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

	victims, ok, msg := s.planForLocked(newbie, occ, gpu, 30000, 32000, 1600, 0, false)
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
	if _, ok, _ := s.planForLocked(newbie, occ, gpu, 30000, 32000, 400, 0, false); !ok {
		t.Fatal("legacy budget: 7566 ≤ 7688 should fit")
	}
	big := &config.Entry{ID: "big-gpu", Tier: "secondary", Placement: "gpu",
		ManualRes: true, Resources: config.Resources{VRAMMB: 600}}
	// 7166 + 600 > 7688: does not fit, and a secondary request may not
	// evict the resident primary — must be refused.
	if _, ok, _ := s.planForLocked(big, occ, gpu, 30000, 32000, 600, 0, false); ok {
		t.Fatal("legacy budget: 7766 > 7688 should not fit")
	}
}

// The 2026-12-20 17:54 incident: qwen4 carried a VmRSS-inflated learned RAM
// peak (22909MB) above what the machine could offer, and every start attempt
// died with a bare "insufficient memory" that named no resource. The refusal
// must say which budget is short and by how much.
func TestNoFitMessageNamesShortRAMWithNumbers(t *testing.T) {
	t.Parallel()

	s := testScheduler()
	qwen4 := &config.Entry{ID: "qwen4", Placement: "gpu"} // learned 7214 / 22909
	// Card is fine (7353 free ≥ 7214); the machine offers less RAM than the
	// phantom peak needs: ext = 27735-23500 = 4235 > 2500 reserve →
	// avail = 23500 - 1735 = 21765 < 22909.
	gpu := runtime.GPUStats{OK: true, TotalMB: 8188, FreeMB: 7353, UsedMB: 497}

	_, ok, msg := s.planForLocked(qwen4, nil, gpu, 23500, 27735, 7214, 22909, false)
	if ok {
		t.Fatal("RAM-short request must be refused")
	}
	if !strings.Contains(msg, "RAM: need 22909MB") || !strings.Contains(msg, "avail 21765MB") {
		t.Fatalf("refusal must name the short RAM budget with numbers, got %q", msg)
	}
	if strings.Contains(msg, "VRAM: need") {
		t.Fatalf("VRAM side fits (7353 ≥ 7214) and must not be reported, got %q", msg)
	}
}

// The mirror case: VRAM is the binding constraint, and the message must say
// so instead of blaming RAM.
func TestNoFitMessageNamesShortVRAMWithNumbers(t *testing.T) {
	t.Parallel()

	s := testScheduler()
	qwen4 := &config.Entry{ID: "qwen4", Placement: "gpu"}
	// 7188MB held by non-deck usage: avail = 1000 - (7188-500) < 7214.
	gpu := runtime.GPUStats{OK: true, TotalMB: 8188, FreeMB: 1000, UsedMB: 7188}

	_, ok, msg := s.planForLocked(qwen4, nil, gpu, 24000, 27735, 7214, 1000, false)
	if ok {
		t.Fatal("VRAM-short request must be refused")
	}
	if !strings.Contains(msg, "VRAM: need 7214MB") {
		t.Fatalf("refusal must name the short VRAM budget, got %q", msg)
	}
	// "VRAM: need" contains "RAM: need" as a substring, so match the item
	// boundary, not the bare prefix.
	if strings.Contains(msg, "; RAM: need") || strings.Contains(msg, "(RAM: need") {
		t.Fatalf("RAM side fits and must not be reported, got %q", msg)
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

// The 2026-12-21 incident: rp-lora's measured idle footprint (6838MB) fit
// the free-memory budget beside two idle GPU secondaries, so nothing was
// evicted — yet a long-prompt decode needs transient compute memory the idle
// measurement does not show, and the process OOMed three times in a row,
// each retry re-planning into the same cohabitation trap. A GPU entry whose
// previous generation died abnormally must clear the way like a first run,
// even with a measured footprint.
func TestCrashedGPURetryClearsWay(t *testing.T) {
	t.Parallel()

	s := testScheduler()
	embed := &config.Entry{ID: "jina-v5-embed", Tier: "secondary", Placement: "gpu"}
	rerank := &config.Entry{ID: "jina-rerank", Tier: "secondary", Placement: "gpu"}
	occ := []occupant{
		gpuOcc("jina-v5-embed", embed, 278),
		gpuOcc("jina-rerank", rerank, 222),
	}
	// Card with only the secondaries + a little desktop usage: the measured
	// 6838MB request fits the budget without evicting anybody — the trap.
	gpu := runtime.GPUStats{OK: true, TotalMB: 8188, FreeMB: 7400, UsedMB: 788}
	rp := &config.Entry{ID: "qwen4-35b-a3b-rp-lora", Placement: "gpu"}

	// Without the crash mark the plan stays as before: budget passes, nobody
	// is evicted (a clean request must not needlessly clear the card).
	victims, ok, msg := s.planForLocked(rp, occ, gpu, 30000, 32000, 6838, 3500, false)
	if !ok || len(victims) != 0 {
		t.Fatalf("clean request beside idle secondaries must pass the budget, got ok=%v victims=%+v (%s)", ok, victims, msg)
	}
	// With the crash mark every idle evictable GPU occupant is released.
	victims, ok, msg = s.planForLocked(rp, occ, gpu, 30000, 32000, 6838, 3500, true)
	if !ok {
		t.Fatalf("crashed retry must be allowed to clear the way, got no_fit: %s", msg)
	}
	got := map[string]bool{}
	for _, v := range victims {
		got[v.id] = true
	}
	if !got["jina-v5-embed"] || !got["jina-rerank"] {
		t.Fatalf("crashed retry must evict the idle GPU cohabitants, got %v", got)
	}
}

// Crash-aware clear-way still spares busy occupants: a secondary mid-chunk
// is not killed, so nothing is lost mid-computation. The primary waits (the
// request queues) until the occupant finishes, then evicts it.
func TestCrashedGPURetrySparesBusyOccupant(t *testing.T) {
	t.Parallel()

	s := testScheduler()
	tts := &config.Entry{ID: "kokoro-tts-cuda", Tier: "secondary", Placement: "gpu",
		ManualRes: true, Resources: config.Resources{VRAMMB: 1200}}
	embed := &config.Entry{ID: "embed", Tier: "secondary", Placement: "gpu"}
	busy := gpuOcc("kokoro-tts-cuda", tts, 1200)
	busy.idle = false // mid-chunk: must not be killed
	occ := []occupant{busy, gpuOcc("embed", embed, 146)}
	gpu := runtime.GPUStats{OK: true, TotalMB: 8188, FreeMB: 7000, UsedMB: 1588}
	rp := &config.Entry{ID: "qwen4", Placement: "gpu"}

	victims, ok, msg := s.planForLocked(rp, occ, gpu, 30000, 32000, 6838, 3500, true)
	if !ok {
		t.Fatalf("expected clear-way to proceed, got no_fit: %s", msg)
	}
	if len(victims) != 1 || victims[0].id != "embed" {
		t.Fatalf("busy occupant must be spared and the idle embed evicted, got %+v", victims)
	}
}

// The secondary headroom floor: a secondary GPU entry must leave at least
// budgets.secondary_min_free_mb free after it starts, so a resident primary
// keeps decode-time headroom. When the floor cannot be met the secondary is
// refused (on_no_fit) and one-api falls back to another channel; a primary
// with the same numbers is not bound by the floor, and a config without the
// floor keeps the old behaviour.
func TestSecondaryHeadroomFloor(t *testing.T) {
	t.Parallel()

	s := testScheduler()
	s.cfg.Budgets.SecondaryMinFreeMB = 600
	embed := &config.Entry{ID: "jina-v5-embed", Tier: "secondary", Placement: "gpu",
		ManualRes: true, Resources: config.Resources{VRAMMB: 300}}
	prim := &config.Entry{ID: "qwen4", Placement: "gpu"}
	occ := []occupant{}

	// 800MB free (desktop within reserve): the 300MB model fits, but only
	// 500MB would remain — below the 600MB floor. Refuse, naming the floor.
	tight := runtime.GPUStats{OK: true, TotalMB: 8188, FreeMB: 800, UsedMB: 300}
	_, ok, msg := s.planForLocked(embed, occ, tight, 30000, 32000, 300, 512, false)
	if ok {
		t.Fatal("secondary must be refused when the headroom floor cannot be met")
	}
	if !strings.Contains(msg, "headroom floor") {
		t.Fatalf("refusal must name the headroom floor, got %q", msg)
	}
	// A primary with the same numbers is not bound by the floor.
	if _, ok, msg := s.planForLocked(prim, occ, tight, 30000, 32000, 300, 512, false); !ok {
		t.Fatalf("primary must not be bound by the secondary headroom floor: %s", msg)
	}
	// 1200MB free: 300 + 600 ≤ 1200 → the secondary starts, no eviction.
	roomy := runtime.GPUStats{OK: true, TotalMB: 8188, FreeMB: 1200, UsedMB: 300}
	if _, ok, msg := s.planForLocked(embed, occ, roomy, 30000, 32000, 300, 512, false); !ok {
		t.Fatalf("secondary must start when the floor is met: %s", msg)
	}
	// Without the floor configured, the old behaviour applies: 300 fits 800.
	s2 := testScheduler()
	if _, ok, _ := s2.planForLocked(embed, occ, tight, 30000, 32000, 300, 512, false); !ok {
		t.Fatal("floor unset: 300MB secondary must fit 800MB free as before")
	}
}
