package instance

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestStatusJSONAndTerminal(t *testing.T) {
	s := Status{
		WorkloadID: "wl-1",
		InstanceID: "inst-1",
		Phase:      PhaseFailed,
		Exit:       &ExitStatus{Exited: true, Code: 137, Signal: "SIGKILL", OOMKilled: true},
	}
	b, err := json.Marshal(s)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"phase":"Failed"`) || !strings.Contains(string(b), `"oomKilled":true`) {
		t.Errorf("unexpected JSON: %s", b)
	}
	if !PhaseFailed.Terminal() || !PhaseStopped.Terminal() {
		t.Error("Failed and Stopped should be terminal")
	}
	if PhaseRunning.Terminal() {
		t.Error("Running should not be terminal")
	}
}

func TestMemRecorderAndReporter(t *testing.T) {
	rec := NewMemRecorder()
	fixed := time.Date(2026, 12, 14, 0, 0, 0, 0, time.UTC)
	rec.now = func() time.Time { return fixed }

	rp := Reporter{WorkloadID: "wl-1", InstanceID: "inst-1", OperationID: "op-1", Recorder: rec}
	rp.Emit("Pulled", "image ready")
	rp.Emit("Ready", "readiness passed")

	events := rec.Events()
	if len(events) != 2 {
		t.Fatalf("got %d events, want 2", len(events))
	}
	if events[0].InstanceID != "inst-1" || events[0].WorkloadID != "wl-1" || events[0].OperationID != "op-1" {
		t.Errorf("missing correlation IDs: %+v", events[0])
	}
	if !events[0].Time.Equal(fixed) {
		t.Errorf("event time = %v, want %v", events[0].Time, fixed)
	}
	if events[1].Type != "Ready" {
		t.Errorf("event[1].Type = %q, want Ready", events[1].Type)
	}

	// Returned slice is a copy.
	events[0].Message = "mutated"
	if rec.Events()[0].Message == "mutated" {
		t.Error("Events() should return a copy")
	}
}

// fakeDoer returns a canned status code (or error) and counts calls.
type fakeDoer struct {
	code    int
	err     error
	calls   int
	readyAt int // become 2xx on this call number (1-based); 0 = always use code
}

func (f *fakeDoer) Do(req *http.Request) (*http.Response, error) {
	f.calls++
	if f.err != nil {
		return nil, f.err
	}
	code := f.code
	if f.readyAt > 0 && f.calls >= f.readyAt {
		code = 200
	}
	return &http.Response{StatusCode: code, Body: io.NopCloser(strings.NewReader(""))}, nil
}

func TestHTTPProber(t *testing.T) {
	ctx := context.Background()
	if err := (HTTPProber{Get: HTTPGet{Port: 3000, Path: "ready"}, Do: &fakeDoer{code: 200}}).Probe(ctx); err != nil {
		t.Errorf("200 should be ready: %v", err)
	}
	if err := (HTTPProber{Get: HTTPGet{Port: 3000, Path: "/ready"}, Do: &fakeDoer{code: 503}}).Probe(ctx); err == nil {
		t.Error("503 should not be ready")
	}
	if err := (HTTPProber{Get: HTTPGet{Port: 3000}, Do: &fakeDoer{err: errors.New("conn refused")}}).Probe(ctx); err == nil {
		t.Error("connection error should not be ready")
	}
}

func TestWaitReadyBecomesReady(t *testing.T) {
	p := HTTPProber{Get: HTTPGet{Port: 3000, Path: "/ready"}, Do: &fakeDoer{code: 503, readyAt: 3}}
	ctx, cancel := context.WithTimeout(context.Background(), time.Second)
	defer cancel()
	if err := WaitReady(ctx, p, time.Millisecond); err != nil {
		t.Errorf("WaitReady: %v", err)
	}
}

func TestWaitReadyTimesOut(t *testing.T) {
	p := HTTPProber{Get: HTTPGet{Port: 3000, Path: "/ready"}, Do: &fakeDoer{code: 503}}
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	if err := WaitReady(ctx, p, time.Millisecond); err == nil {
		t.Error("expected timeout error when never ready")
	}
}

type fakeStopper struct {
	deleted bool
	err     error
}

func (f *fakeStopper) Delete(context.Context, string, bool) error {
	f.deleted = true
	return f.err
}

type fakeDiscarder struct {
	discarded bool
	err       error
}

func (f *fakeDiscarder) Discard(context.Context, string) error {
	f.discarded = true
	return f.err
}

func TestCleanupAllStepsRun(t *testing.T) {
	instDir := filepath.Join(t.TempDir(), "inst-1")
	if err := os.MkdirAll(instDir, 0o700); err != nil {
		t.Fatal(err)
	}
	st := &fakeStopper{}
	ds := &fakeDiscarder{}
	c := Cleanup{Stopper: st, Discarder: ds}

	if err := c.Instance(context.Background(), "inst-1", "/rootfs", instDir); err != nil {
		t.Fatalf("Instance: %v", err)
	}
	if !st.deleted || !ds.discarded {
		t.Error("expected stopper and discarder to be called")
	}
	if _, err := os.Stat(instDir); !errors.Is(err, os.ErrNotExist) {
		t.Error("instance dir should be removed")
	}
}

func TestCleanupContinuesOnError(t *testing.T) {
	instDir := filepath.Join(t.TempDir(), "inst-1")
	if err := os.MkdirAll(instDir, 0o700); err != nil {
		t.Fatal(err)
	}
	st := &fakeStopper{err: errors.New("delete boom")}
	ds := &fakeDiscarder{err: errors.New("discard boom")}
	c := Cleanup{Stopper: st, Discarder: ds}

	err := c.Instance(context.Background(), "inst-1", "/rootfs", instDir)
	if err == nil {
		t.Fatal("expected a combined error")
	}
	// Despite earlier errors, the instance dir is still removed.
	if _, statErr := os.Stat(instDir); !errors.Is(statErr, os.ErrNotExist) {
		t.Error("instance dir should still be removed after earlier errors")
	}
	if !strings.Contains(err.Error(), "delete boom") || !strings.Contains(err.Error(), "discard boom") {
		t.Errorf("combined error missing causes: %v", err)
	}
}
