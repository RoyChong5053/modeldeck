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
