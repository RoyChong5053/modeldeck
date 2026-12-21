package sched

import (
	"context"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"modeldeck/internal/config"
	"modeldeck/internal/events"
	"modeldeck/internal/runtime"
)

type reservation struct {
	kind  string // starting | stopping
	entry *config.Entry
	vram  int64
	ram   int64
	port  int
}

// NoFitError is returned when an entry cannot be started under the current
// constraints and the queue/reject policy says to give up.
type NoFitError struct{ Reason string }

func (e *NoFitError) Error() string { return "cannot start: " + e.Reason }

// BusyError is returned when an entry is already serving its maximum number
// of concurrent requests (Entry.MaxInflight). It is a capacity signal, not a
// fault: the proxy answers 503 + Retry-After + code "deck_busy" so the
// scheduler in front (one-api) fails over to another channel instead of
// letting the request hang inside a serial llama.cpp queue until it times out.
type BusyError struct {
	Entry    string
	Inflight int64
	Limit    int
}

func (e *BusyError) Error() string {
	return fmt.Sprintf("model busy: %s has %d/%d requests in flight", e.Entry, e.Inflight, e.Limit)
}

// Scheduler enforces the three-layer constraints (port, resources, preferences)
// and owns the idle-TTL reaper.
type Scheduler struct {
	cfg *config.Config
	sup *runtime.Supervisor

	mu       sync.Mutex
	waitCh   chan struct{}
	reserved map[string]reservation
}

func New(cfg *config.Config, sup *runtime.Supervisor) *Scheduler {
	s := &Scheduler{
		cfg:      cfg,
		sup:      sup,
		waitCh:   make(chan struct{}),
		reserved: map[string]reservation{},
	}
	sup.OnStateChange = func(string) {
		s.mu.Lock()
		s.broadcastLocked()
		s.mu.Unlock()
	}
	return s
}

func (s *Scheduler) broadcastLocked() {
	close(s.waitCh)
	s.waitCh = make(chan struct{})
}

// Acquire ensures the entry is Ready, holding one in-flight slot until Release.
func (s *Scheduler) Acquire(ctx context.Context, e *config.Entry) (*runtime.Runtime, error) {
	var deadline time.Time
	if q := s.cfg.Budgets.QueueTimeoutS; q > 0 {
		deadline = time.Now().Add(time.Duration(q) * time.Second)
	}
	loggedNoFit := false

	for {
		s.mu.Lock()

		if _, busy := s.reserved[e.ID]; busy {
			ch := s.waitCh
			s.mu.Unlock()
			if err := waitCh(ctx, ch, remaining(deadline)); err != nil {
				return nil, err
			}
			continue
		}

		if rt := s.sup.Get(e.ID); rt != nil && rt.State() == runtime.StateReady {
			// Admission control: a ready but saturated entry says "busy" now
			// (503 deck_busy) instead of accepting a request it can only
			// queue behind the current one. The check and the increment both
			// happen under s.mu, so two Acquires cannot both squeeze past a
			// limit of 1.
			if limit := e.MaxInflight; limit > 0 {
				if inflight := rt.Inflight(); inflight >= int64(limit) {
					s.mu.Unlock()
					return nil, &BusyError{Entry: e.ID, Inflight: inflight, Limit: limit}
				}
			}
			rt.IncInflight()
			s.mu.Unlock()
			return rt, nil
		}

		victims, ok, msg := s.planLocked(e)
		if !ok {
			onNoFit := s.cfg.Budgets.OnNoFit
			if e.OnNoFit != "" {
				onNoFit = e.OnNoFit
			}
			if !loggedNoFit {
				// One line per request: why the deck refused to start it.
				// Goes to journald and to the WebUI event feed.
				events.Emit("sched", e.ID, "%s: cannot start (%s) -> %s", e.ID, msg, onNoFit)
				loggedNoFit = true
			}
			if onNoFit == "reject" {
				s.mu.Unlock()
				return nil, &NoFitError{Reason: msg}
			}
			ch := s.waitCh
			s.mu.Unlock()
			if err := waitCh(ctx, ch, remaining(deadline)); err != nil {
				return nil, err
			}
			continue
		}
		if len(victims) > 0 {
			ids := make([]string, 0, len(victims))
			for _, v := range victims {
				ids = append(ids, v.id)
			}
			reason := ""
			if msg != "" {
				reason = " (" + msg + ")"
			}
			events.Emit("sched", e.ID, "starting %s: evicting %s%s", e.ID, strings.Join(ids, ", "), reason)
		}

		lv, lr := s.learned(e)
		s.reserved[e.ID] = reservation{
			kind: "starting", entry: e,
			vram: entryVRAM(e, s.sup.Get(e.ID), lv), ram: entryRAM(e, s.sup.Get(e.ID), lr), port: e.Port,
		}
		for _, v := range victims {
			s.reserved[v.id] = reservation{kind: "stopping", entry: v.entry, vram: v.vram, ram: v.ram, port: v.port}
		}
		s.broadcastLocked()
		s.mu.Unlock()

		for _, v := range victims {
			if v.entry.Pinned {
				// The model was kept warm on purpose; say so, because it is
				// being given up to serve this request.
				events.Emit("sched", e.ID, "released locked %s to make room for %s", v.id, e.ID)
			}
			_ = s.sup.Stop(v.id)
			s.mu.Lock()
			delete(s.reserved, v.id)
			s.broadcastLocked()
			s.mu.Unlock()
		}

		rt, err := s.sup.Start(ctx, e)

		s.mu.Lock()
		delete(s.reserved, e.ID)
		s.broadcastLocked()
		s.mu.Unlock()
		if err != nil {
			return nil, err
		}
		rt.IncInflight()
		return rt, nil
	}
}

// Ensure warms an entry without holding a request slot. An entry that is
// already ready needs no warm-up: return at once even if it is busy serving
// requests (Ensure must never be turned away by the busy admission check).
func (s *Scheduler) Ensure(ctx context.Context, e *config.Entry) error {
	if rt := s.sup.Get(e.ID); rt != nil && rt.State() == runtime.StateReady {
		rt.Touch()
		return nil
	}
	rt, err := s.Acquire(ctx, e)
	if err != nil {
		return err
	}
	s.Release(rt)
	return nil
}

func (s *Scheduler) Release(rt *runtime.Runtime) {
	if rt == nil {
		return
	}
	rt.DecInflight()
	rt.Touch()
	s.mu.Lock()
	s.broadcastLocked()
	s.mu.Unlock()
}

// ReleaseIdle stops every loaded entry that is not serving a request right
// now. It is the manual "release VRAM" path: locked entries are only stopped
// when includePinned is true, and an entry that becomes busy is skipped.
func (s *Scheduler) ReleaseIdle(includePinned bool) []string {
	var stopped []string
	for _, rt := range s.sup.List() {
		if rt.State() != runtime.StateReady || rt.Inflight() > 0 {
			continue
		}
		e := rt.Entry
		if e.Pinned && !includePinned {
			continue
		}
		s.mu.Lock()
		if _, busy := s.reserved[e.ID]; busy {
			s.mu.Unlock()
			continue
		}
		// Re-check under the lock: Acquire takes the same lock to raise
		// inflight, so checking here closes the window between the first
		// inflight read and marking the entry as stopping.
		if rt.Inflight() > 0 {
			s.mu.Unlock()
			continue
		}
		s.reserved[e.ID] = reservation{kind: "stopping", entry: e, vram: liveVRAM(rt), ram: liveRAM(rt), port: e.Port}
		s.broadcastLocked()
		s.mu.Unlock()

		_ = s.sup.Stop(e.ID)

		s.mu.Lock()
		delete(s.reserved, e.ID)
		s.broadcastLocked()
		s.mu.Unlock()
		stopped = append(stopped, e.ID)
	}
	return stopped
}

// Stop stops an entry through the scheduler so waiters are woken.
func (s *Scheduler) Stop(id string) {
	rt := s.sup.Get(id)
	if rt == nil {
		return
	}
	s.mu.Lock()
	if _, busy := s.reserved[id]; busy {
		s.mu.Unlock()
		return
	}
	s.reserved[id] = reservation{kind: "stopping", entry: rt.Entry, vram: liveVRAM(rt), ram: liveRAM(rt), port: rt.Entry.Port}
	s.broadcastLocked()
	s.mu.Unlock()

	_ = s.sup.Stop(id)

	s.mu.Lock()
	delete(s.reserved, id)
	s.broadcastLocked()
	s.mu.Unlock()
}

// Run starts the idle-TTL reaper until ctx is cancelled.
func (s *Scheduler) Run(ctx context.Context) {
	ticker := time.NewTicker(time.Second)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			s.reap()
		}
	}
}

func (s *Scheduler) reap() {
	def := s.cfg.Budgets.TTLDefaultS
	for _, rt := range s.sup.List() {
		if rt.State() != runtime.StateReady {
			continue
		}
		e := rt.Entry
		// A locked entry is never reaped for being idle: that is the whole
		// point of locking it (no reloading from disk). EvictAfterIdleS is an
		// explicit idle limit that overrides both the lock and the TTL: a
		// primary model can be told "unload me after N idle seconds" without
		// unlocking it.
		if rt.Inflight() > 0 {
			continue
		}
		limitS := idleLimitSeconds(e, def)
		if limitS <= 0 {
			continue
		}
		if time.Since(rt.LastUsed()) < time.Duration(limitS)*time.Second {
			continue
		}
		s.mu.Lock()
		if _, busy := s.reserved[e.ID]; busy {
			s.mu.Unlock()
			continue
		}
		s.reserved[e.ID] = reservation{kind: "stopping", entry: e, vram: liveVRAM(rt), ram: liveRAM(rt), port: e.Port}
		s.broadcastLocked()
		s.mu.Unlock()

		_ = s.sup.Stop(e.ID)

		s.mu.Lock()
		delete(s.reserved, e.ID)
		s.broadcastLocked()
		s.mu.Unlock()
	}
}

type occupant struct {
	id    string
	entry *config.Entry
	rt    *runtime.Runtime
	kind  string // running | starting | stopping
	vram  int64
	ram   int64
	port  int
	idle  bool
	last  time.Time
}

func (s *Scheduler) occupantsLocked() []occupant {
	var out []occupant
	seen := map[string]bool{}
	for _, rt := range s.sup.List() {
		st := rt.State()
		if st != runtime.StateReady && st != runtime.StateStarting {
			continue
		}
		o := occupant{
			id: rt.Entry.ID, entry: rt.Entry, rt: rt,
			kind: "running", port: rt.Entry.Port,
			idle: rt.Inflight() == 0, last: rt.LastUsed(),
			vram: liveVRAM(rt), ram: liveRAM(rt),
		}
		if st == runtime.StateStarting {
			o.kind = "starting"
			o.idle = false
		}
		out = append(out, o)
		seen[o.id] = true
	}
	for id, r := range s.reserved {
		if seen[id] {
			for i := range out {
				if out[i].id == id {
					out[i].idle = false
					if r.kind == "stopping" {
						out[i].kind = "stopping"
					}
				}
			}
			continue
		}
		out = append(out, occupant{
			id: id, entry: r.entry, kind: r.kind, port: r.port,
			vram: r.vram, ram: r.ram, idle: false, last: time.Now(),
		})
		seen[id] = true
	}
	return out
}

// planLocked decides which occupants must be evicted to start e, and whether
// that is feasible without interrupting in-flight requests.
func (s *Scheduler) planLocked(e *config.Entry) ([]occupant, bool, string) {
	occ := s.occupantsLocked()
	lv, lr := s.learned(e)
	rt := s.sup.Get(e.ID)
	// A previous generation that died abnormally (StateFailed: CUDA OOM
	// mid-load or mid-decode, aborted, spawn error) marks this entry for the
	// crash-aware clear-way in planForLocked. The state persists until the
	// next Start flips it to starting, so every retry plan sees it.
	prevFailed := rt != nil && rt.State() == runtime.StateFailed
	return s.planForLocked(e, occ, s.sup.GPU(), runtime.MemAvailableMB(), runtime.MemTotalMB(),
		entryVRAM(e, rt, lv), entryRAM(e, rt, lr), prevFailed)
}

// planForLocked is the decision core of planLocked with every input passed
// in, so tests can drive it without a live supervisor or host telemetry.
// prevFailed reports that the entry's previous generation died abnormally.
func (s *Scheduler) planForLocked(e *config.Entry, occ []occupant, gpu runtime.GPUStats,
	memAvailMB, memTotalMB int64, ev, er int64, prevFailed bool,
) ([]occupant, bool, string) {
	victim := map[string]bool{}
	add := func(o occupant) {
		if o.id != e.ID {
			victim[o.id] = true
		}
	}

	if e.Port > 0 {
		for _, o := range occ {
			if o.port == e.Port {
				add(o)
			}
		}
	}
	for _, o := range occ {
		if contains(e.MutexWith, o.id) || contains(o.entry.MutexWith, e.ID) {
			add(o)
		}
	}
	if e.Exclusive {
		for _, o := range occ {
			add(o)
		}
	}
	// First-run rule: a GPU entry whose memory has never been measured must
	// not guess — clear the way. Every idle evictable GPU occupant is
	// released so the unknown model can load onto an empty card; its real
	// footprint is recorded afterwards for the next planning round. Without
	// this, an unknown request sees budget 0 (entryVRAM = 0) and evicts
	// nobody, then OOMs mid-load.
	if e.Placement == "gpu" && gpu.OK && ev == 0 {
		for _, o := range occ {
			if o.entry.Placement == "gpu" && canEvictFor(e, o) {
				victim[o.id] = true
			}
		}
	}
	// Crash-aware clear-way: a GPU entry whose previous generation died
	// abnormally must not retry into the same cohabitation trap. The
	// 2026-12-21 incident: rp-lora's measured idle footprint fit the budget
	// beside two idle GPU secondaries, yet a long-prompt decode needs
	// transient compute memory (cublas workspace, graph buffers) that the
	// idle measurement does not show; it OOMed three times in a row, each
	// retry passing the same budget and sharing the card the same way. A
	// measured footprint (ev > 0) does not exempt a crashed entry: every
	// idle evictable GPU occupant is released, exactly like the first-run
	// rule above. Busy occupants are still spared — the request queues until
	// their computation finishes, so nothing is killed mid-flight.
	if e.Placement == "gpu" && gpu.OK && prevFailed {
		for _, o := range occ {
			if o.entry.Placement == "gpu" && canEvictFor(e, o) {
				victim[o.id] = true
			}
		}
	}
	// Safety: two GPU entries with unmeasured memory must not start together on
	// a first run (an 8GB card would OOM). Once measured, the budget decides.
	if s.cfg.Budgets.SerializeUnknownGPUOn() && e.Placement == "gpu" && ev == 0 {
		for _, o := range occ {
			if o.entry.Placement == "gpu" && o.vram == 0 {
				add(o)
			}
		}
	}

	// Hard victims must be stoppable right now.
	//
	// A pinned (locked) entry may be released here: locking only means "keep
	// this model warm so it does not have to be reloaded from disk". A request
	// that comes in always wins over keeping a model warm, otherwise the deck
	// would hold VRAM hostage and refuse to serve. Only `evictable: false`
	// (and an entry that is busy with a request) really blocks the start.
	for _, o := range occ {
		if !victim[o.id] {
			continue
		}
		if o.kind == "starting" || o.kind == "stopping" {
			return nil, false, fmt.Sprintf("%s is starting or stopping", o.id)
		}
		if !o.entry.EvictableOK() {
			return nil, false, fmt.Sprintf("%s is not evictable", o.id)
		}
		if !o.idle {
			return nil, false, fmt.Sprintf("%s is serving a request", o.id)
		}
	}

	// Start-concurrency cap.
	starting := 0
	for _, o := range occ {
		if o.kind == "starting" {
			starting++
		}
	}
	if starting+1 > s.cfg.Budgets.MaxStarting {
		return nil, false, "start concurrency limit reached"
	}

	// Resource budgets.
	//
	// Prefer real free memory over the per-process sum: the sum only sees
	// what modeldeck declared or measured, while the card also carries the
	// desktop session and under-declared entries, and it misses all of it
	// (the classic "sum fits, load OOMs"). Free memory already excludes
	// everything that is running, so only reservations whose process has not
	// allocated yet (kind "starting") need subtracting.
	//
	// Reserve semantics: budgets.*_reserve_mb is the system's allowance (the
	// desktop and anything else modeldeck does not manage). The free-memory
	// measurement already shows what the system actually uses, so subtracting
	// the reserve again would double-charge it. Only usage *beyond* the
	// allowance eats into what is left for models:
	//   external = used - deck-managed usage
	//   avail    = free - max(0, external - reserve)
	// Use nvidia-smi's `memory.used` for external usage rather than
	// (total - free): on NVIDIA cards the driver reserves a chunk of VRAM that
	// is in neither `used` nor `free` (e.g. ~338MB on an 8188MB laptop GPU).
	// Counting that reserved gap as external usage made a model that fits
	// look oversized on an otherwise empty card.
	// Without free-memory telemetry the legacy total-minus-reserve vs
	// resident-sum check applies as before.
	var (
		useV, useR       bool
		freeV, freeR     bool // budgets come from actual free memory
		availV, availR   int64
		usageV, usageR   int64 // what the deck-managed residents occupy
		allV, allR       int64 // incl. victims-to-be, for the external estimate
		victimV, victimR int64
	)
	if gpu.OK && gpu.TotalMB > 0 {
		useV = true
		freeV = gpu.FreeMB > 0
	}
	freeR = memAvailMB > 0
	if freeR || memTotalMB > 0 {
		useR = true
		if !freeR {
			availR = memTotalMB - int64(s.cfg.Budgets.RAMReserveMB)
		}
	}
	for _, o := range occ {
		allV += o.vram
		allR += o.ram
		if victim[o.id] {
			victimV += o.vram
			victimR += o.ram
			continue
		}
		usageV += o.vram
		usageR += o.ram
	}
	if useV {
		availV = int64(gpu.TotalMB) - int64(s.cfg.Budgets.VRAMReserveMB)
		if freeV {
			availV = int64(gpu.FreeMB)
			// External usage is what non-deck processes hold according to
			// nvidia-smi. Prefer UsedMB: Total-Free also includes the
			// driver-reserved gap, which is not usable but is not usage.
			extUsed := int64(gpu.UsedMB)
			if extUsed <= 0 {
				extUsed = int64(gpu.TotalMB) - int64(gpu.FreeMB)
			}
			if ext := extUsed - allV; ext > int64(s.cfg.Budgets.VRAMReserveMB) {
				availV -= ext - int64(s.cfg.Budgets.VRAMReserveMB)
			}
			// Victims are about to be released: their memory is still in
			// FreeMB's complement, but will be available for this start.
			availV += victimV
			for _, o := range occ {
				if victim[o.id] || o.kind != "starting" {
					continue
				}
				availV -= o.vram // not visible in the free-memory sample yet
			}
		} else {
			availV -= usageV // legacy mode: residents are not part of the budget yet
		}
	}
	if useR {
		if freeR {
			availR = memAvailMB
			if ext := memTotalMB - memAvailMB - allR; ext > int64(s.cfg.Budgets.RAMReserveMB) {
				availR -= ext - int64(s.cfg.Budgets.RAMReserveMB)
			}
			availR += victimR
			for _, o := range occ {
				if victim[o.id] || o.kind != "starting" {
					continue
				}
				availR -= o.ram
			}
		} else {
			availR -= usageR
		}
	}
	// A pure CPU entry (no VRAM of its own, placement cpu) is not subject to
	// the VRAM budget. Without this, a GPU entry that grew past the budget
	// would make every CPU-only request fail even though it needs no VRAM.
	// Entries that declare VRAM — including CUDA low-vram entries with a
	// small measured footprint — still go through the VRAM check.
	needsV := ev > 0 || e.Placement == "gpu"
	// Secondary headroom floor: a secondary GPU entry must not consume the
	// last of the card. Secondaries (embedding, reranking, TTS, …) usually
	// have a fallback channel elsewhere in one-api, so refusing one when the
	// card is tight is cheap; leaving a resident primary with no decode-time
	// headroom is not — its next long prompt would OOM mid-stream. When the
	// floor cannot be met, the request is refused (on_no_fit) and the caller
	// falls back instead of setting a trap. Primaries are never bound by it,
	// and without free-memory telemetry there is nothing to measure the
	// floor against, so the rule stays out of legacy mode.
	needV := ev
	if needsV && useV && freeV && e.Placement == "gpu" && e.IsSecondary() &&
		s.cfg.Budgets.SecondaryMinFreeMB > 0 {
		needV += int64(s.cfg.Budgets.SecondaryMinFreeMB)
	}

	for (needsV && useV && needV > availV) || (useR && er > availR) {
		cand, found := s.pickVictim(occ, victim, e)
		if !found {
			if ev == 0 && e.Placement == "gpu" {
				return nil, false, "unknown VRAM and not enough idle GPU occupants to clear the way"
			}
			// Name the short resource(s) with their numbers: a bare
			// "insufficient memory" left the 2026-12-20 incident looking
			// like a VRAM problem when the RAM budget (fed by a phantom
			// VmRSS peak) was the one refusing the start.
			var short []string
			if needsV && useV && needV > availV {
				if needV > ev {
					short = append(short, fmt.Sprintf("VRAM: need %dMB (incl %dMB secondary headroom floor), avail %dMB", needV, needV-ev, availV))
				} else {
					short = append(short, fmt.Sprintf("VRAM: need %dMB, avail %dMB", ev, availV))
				}
			}
			if useR && er > availR {
				short = append(short, fmt.Sprintf("RAM: need %dMB, avail %dMB", er, availR))
			}
			return nil, false, fmt.Sprintf("insufficient memory (%s) and no idle evictable entry", strings.Join(short, "; "))
		}
		victim[cand.id] = true
		// Credit the victim's declared footprint. An under-declared victim
		// actually frees more than credited, so the loop keeps evicting only
		// when the card is genuinely tight — the safe direction.
		availV += cand.vram
		availR += cand.ram
	}

	// An entry whose VRAM is unknown cannot be budget-checked (ev = 0 fits
	// any number), so do not gamble when the card is still not comfortably
	// free after clearing the way: refuse and let the queue retry instead of
	// starting a load that would OOM mid-way. Once the entry has run once,
	// its measured footprint replaces this blunt rule.
	if e.Placement == "gpu" && useV && freeV && ev == 0 && availV*2 < int64(gpu.TotalMB) {
		return nil, false, fmt.Sprintf("unknown VRAM and only ~%dMB free after evictions", availV)
	}

	var victims []occupant
	for _, o := range occ {
		if victim[o.id] {
			victims = append(victims, o)
		}
	}
	return victims, true, ""
}

// canEvictFor reports whether o may be evicted to make room for e: a running,
// idle, evictable occupant that is not pinned to e's side and — for a
// secondary request — not a resident primary that has no idle limit.
func canEvictFor(e *config.Entry, o occupant) bool {
	if o.id == e.ID || o.kind != "running" || !o.idle {
		return false
	}
	// A locked (pinned) model is a candidate too — it just ranks lower than
	// an ordinary idle model, so warming up is given up only when there is
	// nothing else left to release.
	if !o.entry.EvictableOK() {
		return false
	}
	if contains(e.TogetherWith, o.id) {
		return false
	}
	// A secondary request must not evict a resident primary model. The
	// only exception is an explicit idle limit on that primary: once it
	// has been idle for EvictAfterIdleS seconds it may be released.
	if e.IsSecondary() && !o.entry.IsSecondary() {
		limit := o.entry.EvictAfterIdleS
		if limit <= 0 || time.Since(o.last) < time.Duration(limit)*time.Second {
			return false
		}
	}
	return true
}

func (s *Scheduler) pickVictim(occ []occupant, victim map[string]bool, e *config.Entry) (occupant, bool) {
	if !e.EvictOthersOK() {
		return occupant{}, false
	}
	var cands []occupant
	for _, o := range occ {
		if victim[o.id] || !canEvictFor(e, o) {
			continue
		}
		cands = append(cands, o)
	}
	if len(cands) == 0 {
		return occupant{}, false
	}
	sort.SliceStable(cands, func(i, j int) bool {
		if cands[i].entry.IsSecondary() != cands[j].entry.IsSecondary() {
			return cands[i].entry.IsSecondary()
		}
		if cands[i].entry.Priority != cands[j].entry.Priority {
			return cands[i].entry.Priority < cands[j].entry.Priority
		}
		if cands[i].entry.Pinned != cands[j].entry.Pinned {
			return !cands[i].entry.Pinned // unlocked idle models go first
		}
		return cands[i].last.Before(cands[j].last)
	})
	return cands[0], true
}

// idleLimitSeconds resolves how long an idle loaded entry may stay in memory.
// EvictAfterIdleS is an explicit limit that overrides both the lock and the
// TTL; a locked entry without one is never reaped (0), and an ordinary entry
// falls back to its TTL.
func idleLimitSeconds(e *config.Entry, def int) int {
	if e.EvictAfterIdleS > 0 {
		return e.EvictAfterIdleS
	}
	if e.Pinned {
		return 0
	}
	return e.TTLSeconds(def)
}

func liveVRAM(rt *runtime.Runtime) int64 {
	if rt == nil {
		return 0
	}
	if rt.Entry.ManualRes && rt.Entry.Resources.VRAMMB > 0 {
		return int64(rt.Entry.Resources.VRAMMB)
	}
	if v := rt.CurVRAMMB(); v > 0 {
		return v
	}
	if v := rt.PeakVRAMMB(); v > 0 {
		return v
	}
	return int64(rt.Entry.Resources.VRAMMB)
}

func liveRAM(rt *runtime.Runtime) int64 {
	if rt == nil {
		return 0
	}
	if rt.Entry.ManualRes && rt.Entry.Resources.RAMMB > 0 {
		return int64(rt.Entry.Resources.RAMMB)
	}
	if v := rt.CurRSSKBVal(); v > 0 {
		return v / 1024
	}
	if v := rt.PeakRSSKBVal(); v > 0 {
		return v / 1024
	}
	return int64(rt.Entry.Resources.RAMMB)
}

// learned returns the persisted measured footprint of e (VRAM MB, RAM MB),
// validated against the current launch script. Zero when nothing usable is
// known — the scheduler plans those as "unknown" and falls back to the
// first-run rules.
func (s *Scheduler) learned(e *config.Entry) (int64, int64) {
	if s.sup == nil {
		return 0, 0
	}
	ms := s.sup.Meas()
	if ms == nil || e.Script == "" {
		return 0, 0
	}
	rec, ok := ms.Validated(e.ID, e.Script)
	if !ok {
		return 0, 0
	}
	return rec.VRAMMB, rec.RAMMB
}

// entryVRAM resolves the VRAM e will occupy when starting. Priority: manual
// declaration (the user's explicit intent — never overridden by observation),
// live sampling, the learned footprint, then the static config value.
func entryVRAM(e *config.Entry, rt *runtime.Runtime, learnedMB int64) int64 {
	if e.ManualRes && e.Resources.VRAMMB > 0 {
		return int64(e.Resources.VRAMMB)
	}
	if rt != nil {
		if v := rt.CurVRAMMB(); v > 0 {
			return v
		}
		if v := rt.PeakVRAMMB(); v > 0 {
			return v
		}
	}
	if learnedMB > 0 {
		return learnedMB
	}
	return int64(e.Resources.VRAMMB)
}

// entryRAM resolves e's RAM footprint with the same priority as entryVRAM.
func entryRAM(e *config.Entry, rt *runtime.Runtime, learnedMB int64) int64 {
	if e.ManualRes && e.Resources.RAMMB > 0 {
		return int64(e.Resources.RAMMB)
	}
	if rt != nil {
		if v := rt.CurRSSKBVal(); v > 0 {
			return v / 1024
		}
		if v := rt.PeakRSSKBVal(); v > 0 {
			return v / 1024
		}
	}
	if learnedMB > 0 {
		return learnedMB
	}
	return int64(e.Resources.RAMMB)
}

func contains(list []string, s string) bool {
	for _, x := range list {
		if x == s {
			return true
		}
	}
	return false
}

func remaining(deadline time.Time) *time.Duration {
	if deadline.IsZero() {
		return nil
	}
	d := time.Until(deadline)
	return &d
}

func waitCh(ctx context.Context, ch <-chan struct{}, max *time.Duration) error {
	var (
		timer *time.Timer
		tc    <-chan time.Time
	)
	if max != nil {
		if *max <= 0 {
			return &NoFitError{Reason: "queue timeout"}
		}
		timer = time.NewTimer(*max)
		tc = timer.C
		defer timer.Stop()
	}
	select {
	case <-ch:
		return nil
	case <-ctx.Done():
		return ctx.Err()
	case <-tc:
		return &NoFitError{Reason: "queue timeout"}
	}
}
