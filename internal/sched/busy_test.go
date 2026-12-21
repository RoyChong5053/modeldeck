package sched

import (
	"context"
	"errors"
	"testing"
	"time"

	"modeldeck/internal/config"
	"modeldeck/internal/runtime"
)

func newBusyTestScheduler(t *testing.T) (*Scheduler, *config.Entry) {
	t.Helper()
	e := &config.Entry{
		ID: "tiny", Script: "/bin/sleep", Args: []string{"30"},
		Ready: config.Ready{Type: "none"}, Placement: "cpu", MaxInflight: 1,
	}
	cfg := &config.Config{
		Server:  config.Server{StateDir: t.TempDir()},
		Budgets: config.Budgets{},
		Entries: []*config.Entry{e},
	}
	cfg.Normalize()
	sup, err := runtime.NewSupervisor(cfg)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = sup.Stop("tiny") })
	return New(cfg, sup), e
}

// A ready entry at its max_inflight cap must answer BusyError immediately:
// that is the "capacity signal" the proxy turns into 503 deck_busy.
func TestAcquireRejectsWhenInflightLimitReached(t *testing.T) {
	s, e := newBusyTestScheduler(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	rt, err := s.Acquire(ctx, e)
	if err != nil {
		t.Fatalf("first acquire: %v", err)
	}
	if _, err := s.Acquire(ctx, e); err == nil {
		t.Fatal("second acquire must be rejected while the first is in flight")
	} else {
		var busy *BusyError
		if !errors.As(err, &busy) {
			t.Fatalf("want BusyError, got %T: %v", err, err)
		}
		if busy.Limit != 1 || busy.Inflight != 1 {
			t.Fatalf("unexpected busy error fields: %+v", busy)
		}
	}

	// Ensure (WebUI start / warm-up) must not be turned away by a busy entry.
	if err := s.Ensure(ctx, e); err != nil {
		t.Fatalf("Ensure on a busy ready entry: %v", err)
	}

	// Releasing the slot lets the next request through.
	s.Release(rt)
	rt2, err := s.Acquire(ctx, e)
	if err != nil {
		t.Fatalf("acquire after release: %v", err)
	}
	s.Release(rt2)
}

// max_inflight 0 keeps the legacy behaviour: concurrent requests are allowed.
func TestAcquireUnlimitedByDefault(t *testing.T) {
	s, e := newBusyTestScheduler(t)
	e.MaxInflight = 0
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	rt1, err := s.Acquire(ctx, e)
	if err != nil {
		t.Fatal(err)
	}
	rt2, err := s.Acquire(ctx, e)
	if err != nil {
		t.Fatalf("unlimited entry must allow concurrent requests: %v", err)
	}
	s.Release(rt1)
	s.Release(rt2)
}
