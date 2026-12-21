package proxy

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"modeldeck/internal/sched"
)

// A busy entry is a capacity signal the scheduler in front can act on:
// HTTP 503, Retry-After, and a machine-readable error code "deck_busy".
func TestAcquireErrorBusyIsCapacitySignal(t *testing.T) {
	s := &Service{}
	w := httptest.NewRecorder()
	s.acquireError(w, &sched.BusyError{Entry: "jina-rerank", Inflight: 1, Limit: 1})

	if w.Code != http.StatusServiceUnavailable {
		t.Fatalf("status = %d, want 503", w.Code)
	}
	if w.Header().Get("Retry-After") == "" {
		t.Fatal("missing Retry-After header")
	}
	var body struct {
		Error struct {
			Message string `json:"message"`
			Code    string `json:"code"`
		} `json:"error"`
	}
	if err := json.Unmarshal(w.Body.Bytes(), &body); err != nil {
		t.Fatalf("body not json: %v", err)
	}
	if body.Error.Code != ErrCodeDeckBusy {
		t.Fatalf("error.code = %q, want %q", body.Error.Code, ErrCodeDeckBusy)
	}
	if body.Error.Message == "" {
		t.Fatal("error.message must explain why")
	}
}

// "Cannot start now" (no fit / queue timeout) is reported with the same
// machine-readable code so one-api fails over instead of disabling the node.
func TestAcquireErrorNoFitUsesBusyCode(t *testing.T) {
	s := &Service{}
	w := httptest.NewRecorder()
	s.acquireError(w, &sched.NoFitError{Reason: "queue timeout"})
	if w.Code != http.StatusServiceUnavailable || w.Header().Get("Retry-After") == "" {
		t.Fatalf("status=%d retry-after=%q", w.Code, w.Header().Get("Retry-After"))
	}
	var body struct {
		Error struct {
			Code string `json:"code"`
		} `json:"error"`
	}
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	if body.Error.Code != ErrCodeDeckBusy {
		t.Fatalf("error.code = %q, want deck_busy", body.Error.Code)
	}
}
