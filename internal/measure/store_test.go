package measure

import (
	"os"
	"path/filepath"
	"testing"
	"time"
)

func TestStoreRoundTrip(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "measurements.json")

	s := Load(path)
	s.Update("qwen4", Entry{VRAMMB: 7166, RAMMB: 9000, ScriptMtime: 111, At: time.Now()})
	s.Flush()

	s2 := Load(path)
	got, ok := s2.Get("qwen4")
	if !ok {
		t.Fatal("record lost across reload")
	}
	if got.VRAMMB != 7166 || got.RAMMB != 9000 || got.ScriptMtime != 111 {
		t.Fatalf("record mismatch: %+v", got)
	}
	if _, ok := s2.Get("missing"); ok {
		t.Fatal("unknown id must not resolve")
	}
}

func TestStoreCorruptFileStartsEmpty(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "measurements.json")
	if err := os.WriteFile(path, []byte("{not json"), 0o600); err != nil {
		t.Fatal(err)
	}
	s := Load(path)
	if _, ok := s.Get("anything"); ok {
		t.Fatal("corrupt file must start empty, not fail")
	}
	// And it must still be writable afterwards.
	s.Update("x", Entry{VRAMMB: 1})
	s.Flush()
	if _, err := os.Stat(path); err != nil {
		t.Fatalf("flush after corrupt load failed: %v", err)
	}
}

func TestValidatedByScriptMtime(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	script := filepath.Join(dir, "model.sh")
	if err := os.WriteFile(script, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	mtime := modTime(t, script)

	path := filepath.Join(dir, "measurements.json")
	s := Load(path)
	s.Update("e", Entry{VRAMMB: 100, ScriptMtime: mtime, At: time.Now()})

	if rec, ok := s.Validated("e", script); !ok || rec.VRAMMB != 100 {
		t.Fatalf("matching script mtime must validate, got %+v ok=%v", rec, ok)
	}

	// Touch the script: the record is now stale.
	future := mtime + 60
	if err := os.Chtimes(script, time.Unix(future, 0), time.Unix(future, 0)); err != nil {
		t.Fatal(err)
	}
	if _, ok := s.Validated("e", script); ok {
		t.Fatal("changed script mtime must invalidate the record")
	}

	// A script that cannot be stat'ed does not invalidate: the footprint is
	// still the best available estimate.
	if _, ok := s.Validated("e", filepath.Join(dir, "gone.sh")); !ok {
		t.Fatal("missing script file must not invalidate the record")
	}
}

func TestFlushWritesOnlyWhenDirty(t *testing.T) {
	t.Parallel()

	dir := t.TempDir()
	path := filepath.Join(dir, "sub", "measurements.json") // dir does not exist yet

	s := Load(path)
	s.Flush() // not dirty: must not create the file
	if _, err := os.Stat(path); !os.IsNotExist(err) {
		t.Fatal("flush without updates must not write")
	}

	s.Update("e", Entry{VRAMMB: 5})
	s.Flush()
	b, err := os.ReadFile(path)
	if err != nil {
		t.Fatalf("flush must create parent dirs and write: %v", err)
	}
	if len(b) == 0 {
		t.Fatal("empty file")
	}
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	if perm := st.Mode().Perm(); perm != 0o600 {
		t.Fatalf("file mode = %o, want 600", perm)
	}
}

func modTime(t *testing.T, path string) int64 {
	t.Helper()
	st, err := os.Stat(path)
	if err != nil {
		t.Fatal(err)
	}
	return st.ModTime().Unix()
}
