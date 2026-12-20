package config

import (
	"os"
	"path/filepath"
	"testing"
)

func TestEntryOnNoFitAndEvictOthers(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "entries.yaml")
	const raw = `version: 1
entries:
  - id: tts
    script: /bin/true
    port: 11441
    placement: gpu
    on_no_fit: reject
    evict_others: false
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	e := cfg.Entries[0]
	if e.OnNoFit != "reject" {
		t.Fatalf("on_no_fit = %q, want reject", e.OnNoFit)
	}
	if e.EvictOthersOK() {
		t.Fatalf("evict_others should be false")
	}
	clone := e.Clone()
	if clone.EvictOthers == e.EvictOthers {
		t.Fatalf("Clone should deep-copy EvictOthers")
	}
	if clone.EvictOthersOK() {
		t.Fatalf("cloned evict_others should stay false")
	}
}

func TestEntryTierAndIdleEvict(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "entries.yaml")
	const raw = `version: 1
entries:
  - id: llm
    script: /bin/true
    port: 12888
    pinned: true
    evict_after_idle_s: 7200
  - id: tts
    script: /bin/true
    port: 11441
    placement: gpu
    tier: secondary
`
	if err := os.WriteFile(path, []byte(raw), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg, err := Load(path)
	if err != nil {
		t.Fatalf("Load: %v", err)
	}
	llm, tts := cfg.Entries[0], cfg.Entries[1]
	if llm.TierOr() != "primary" {
		t.Fatalf("empty tier should resolve to primary, got %q", llm.TierOr())
	}
	if llm.IsSecondary() {
		t.Fatalf("empty tier must not be secondary")
	}
	if llm.EvictAfterIdleS != 7200 {
		t.Fatalf("evict_after_idle_s = %d, want 7200", llm.EvictAfterIdleS)
	}
	if !tts.IsSecondary() {
		t.Fatalf("tts tier = %q, want secondary", tts.Tier)
	}

	bad := filepath.Join(dir, "bad.yaml")
	if err := os.WriteFile(bad, []byte("version: 1\nentries:\n  - id: x\n    script: /bin/true\n    port: 1234\n    tier: gold\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := Load(bad); err == nil {
		t.Fatalf("expected invalid tier to be rejected")
	}
}
