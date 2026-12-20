package sched

import (
	"context"
	"fmt"
	"sort"
	"sync"
	"time"

	"modeldeck/internal/config"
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
			rt.IncInflight()
			s.mu.Unlock()
			return rt, nil
		}

		victims, ok, reason := s.planLocked(e)
		if !ok {
			onNoFit := s.cfg.Budgets.OnNoFit
			if e.OnNoFit != "" {
				onNoFit = e.OnNoFit
			}
			if onNoFit == "reject" {
				s.mu.Unlock()
				return nil, &NoFitError{Reason: reason}
			}
			ch := s.waitCh
			s.mu.Unlock()
			if err := waitCh(ctx, ch, remaining(deadline)); err != nil {
				return nil, err
			}
			continue
		}

		s.reserved[e.ID] = reservation{
			kind: "starting", entry: e,
			vram: entryVRAM(e, s.sup.Get(e.ID)), ram: entryRAM(e, s.sup.Get(e.ID)), port: e.Port,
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
				fmt.Printf("[sched] released locked %s to make room for %s\n", v.id, e.ID)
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

// Ensure warms an entry without holding a request slot.
func (s *Scheduler) Ensure(ctx context.Context, e *config.Entry) error {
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
	// Safety: two GPU entries with unmeasured memory must not start together on
	// a first run (an 8GB card would OOM). Once measured, the budget decides.
	if s.cfg.Budgets.SerializeUnknownGPUOn() && e.Placement == "gpu" &&
		entryVRAM(e, s.sup.Get(e.ID)) == 0 {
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
	var (
		useV, useR       bool
		budgetV, budgetR int64
		usageV, usageR   int64
	)
	if gpu := s.sup.GPU(); gpu.OK && gpu.TotalMB > 0 {
		useV = true
		budgetV = gpu.TotalMB - int64(s.cfg.Budgets.VRAMReserveMB)
	}
	if total := runtime.MemTotalMB(); total > 0 {
		useR = true
		budgetR = total - int64(s.cfg.Budgets.RAMReserveMB)
	}
	for _, o := range occ {
		if victim[o.id] {
			continue
		}
		usageV += o.vram
		usageR += o.ram
	}
	ev := entryVRAM(e, s.sup.Get(e.ID))
	er := entryRAM(e, s.sup.Get(e.ID))
	// A pure CPU entry (no VRAM of its own, placement cpu) is not subject to
	// the VRAM budget. Without this, a GPU entry that grew past the budget
	// would make every CPU-only request fail even though it needs no VRAM.
	// Entries that declare VRAM — including CUDA low-vram entries with a
	// small measured footprint — still go through the VRAM check.
	needsV := ev > 0 || e.Placement == "gpu"

	for (needsV && useV && usageV+ev > budgetV) || (useR && usageR+er > budgetR) {
		cand, found := s.pickVictim(occ, victim, e)
		if !found {
			return nil, false, "insufficient memory and no idle evictable entry"
		}
		victim[cand.id] = true
		usageV -= cand.vram
		usageR -= cand.ram
	}

	var victims []occupant
	for _, o := range occ {
		if victim[o.id] {
			victims = append(victims, o)
		}
	}
	return victims, true, ""
}

func (s *Scheduler) pickVictim(occ []occupant, victim map[string]bool, e *config.Entry) (occupant, bool) {
	if !e.EvictOthersOK() {
		return occupant{}, false
	}
	var cands []occupant
	for _, o := range occ {
		if victim[o.id] || o.id == e.ID {
			continue
		}
		if o.kind != "running" || !o.idle {
			continue
		}
		// A locked (pinned) model is a candidate too — it just ranks lower
		// than an ordinary idle model, so warming up is given up only when
		// there is nothing else left to release.
		if !o.entry.EvictableOK() {
			continue
		}
		if contains(e.TogetherWith, o.id) {
			continue
		}
		// A secondary request must not evict a resident primary model. The
		// only exception is an explicit idle limit on that primary: once it
		// has been idle for EvictAfterIdleS seconds it may be released.
		if e.IsSecondary() && !o.entry.IsSecondary() {
			limit := o.entry.EvictAfterIdleS
			if limit <= 0 || time.Since(o.last) < time.Duration(limit)*time.Second {
				continue
			}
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

func entryVRAM(e *config.Entry, rt *runtime.Runtime) int64 {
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
	return int64(e.Resources.VRAMMB)
}

func entryRAM(e *config.Entry, rt *runtime.Runtime) int64 {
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
