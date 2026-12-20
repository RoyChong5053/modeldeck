// Package measure persists the memory footprints (peak VRAM/RAM) that entries
// showed while running, so the scheduler can plan later loads from observed
// data instead of hand-written config values.
//
// The store is deliberately separate from entries.yaml: measurements change
// often (the KV cache grows with context) and are deck-generated data, while
// the config file stays the user's declaration of intent. A record carries
// the mtime of the entry's script so it is invalidated automatically when the
// script (model, quantization, flags) changes.
package measure

import (
	"encoding/json"
	"os"
	"path/filepath"
	"sync"
	"time"
)

// CurrentMetric versions the RAM sampling metric. "anon-v1" records
// RssAnon+RssShmem — the memory a model actually puts under pressure.
// Records from the old VmRSS era overstate mmap'd models (weight files are
// reclaimable cache, not pressure: qwen4-35b-a3b showed 22.9GB "peak RAM"
// for a model whose anonymous footprint is ~1GB) and must not plan budgets.
const CurrentMetric = "anon-v1"

// Entry is one entry's recorded footprint.
type Entry struct {
	VRAMMB      int64     `json:"vram_mb"`
	RAMMB       int64     `json:"ram_mb"`
	ScriptMtime int64     `json:"script_mtime"`     // unix seconds; script mtime when measured
	Metric      string    `json:"metric,omitempty"` // RAM sampling metric version
	At          time.Time `json:"at"`
}

// Store is a concurrency-safe map of entry id -> footprint, backed by a JSON
// file. It flushes itself periodically once dirty.
type Store struct {
	path string

	mu    sync.Mutex
	m     map[string]Entry
	dirty bool
}

// Load reads the store from path (missing or corrupt file = empty store) and
// starts the periodic flusher.
func Load(path string) *Store {
	s := &Store{path: path, m: map[string]Entry{}}
	if b, err := os.ReadFile(path); err == nil {
		var m map[string]Entry
		if json.Unmarshal(b, &m) == nil && m != nil {
			s.m = m
		}
	}
	go s.loop()
	return s
}

func (s *Store) loop() {
	t := time.NewTicker(15 * time.Second)
	defer t.Stop()
	for range t.C {
		s.Flush()
	}
}

// Get returns the recorded footprint of id, if any. Callers that care whether
// the record still matches the current script should use Validated.
func (s *Store) Get(id string) (Entry, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	e, ok := s.m[id]
	return e, ok
}

// Validated returns the record only when it was measured with the current
// version of the script (same mtime). When the script cannot be stat'ed the
// record is trusted: the footprint is still the best available estimate.
//
// A record written under an older RAM metric keeps its VRAM half (sampled
// from nvidia-smi per-PID, never affected by mmap) but reports RAM as 0, so
// the scheduler re-learns it instead of planning against a phantom number.
func (s *Store) Validated(id, script string) (Entry, bool) {
	e, ok := s.Get(id)
	if !ok {
		return Entry{}, false
	}
	if st, err := os.Stat(script); err == nil && st.ModTime().Unix() != e.ScriptMtime {
		return Entry{}, false // script changed since the measurement: stale
	}
	if e.Metric != CurrentMetric {
		e.RAMMB = 0
	}
	return e, true
}

// Update records a footprint and marks the store dirty.
func (s *Store) Update(id string, e Entry) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.m[id] = e
	s.dirty = true
}

// Flush writes the store to disk when dirty (atomic tmp+rename).
func (s *Store) Flush() {
	s.mu.Lock()
	if !s.dirty {
		s.mu.Unlock()
		return
	}
	b, err := json.MarshalIndent(s.m, "", "  ")
	if err != nil {
		s.mu.Unlock()
		return
	}
	s.dirty = false
	s.mu.Unlock()

	if dir := filepath.Dir(s.path); dir != "" {
		_ = os.MkdirAll(dir, 0o755)
	}
	tmp := s.path + ".tmp"
	if err := os.WriteFile(tmp, b, 0o600); err != nil {
		return
	}
	_ = os.Rename(tmp, s.path)
}
