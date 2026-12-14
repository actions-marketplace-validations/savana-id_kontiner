package logship

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"
)

func TestLabelsValidate(t *testing.T) {
	ok := Labels{Workload: "notes", Instance: "i1", Worker: "w1"}
	if err := ok.Validate(); err != nil {
		t.Errorf("valid labels rejected: %v", err)
	}
	if err := (Labels{Instance: "i1", Worker: "w1"}).Validate(); !errors.Is(err, ErrMissingLabel) {
		t.Error("missing workload should fail")
	}
	if err := (Labels{Workload: "a\nb", Instance: "i1", Worker: "w1"}).Validate(); err == nil {
		t.Error("newline in label should fail")
	}
}

func TestStreamLabelsAndMetadataSplit(t *testing.T) {
	l := Labels{Workload: "notes", Instance: "i1", Worker: "w1", Box: "b1", Revision: "r2", Operation: "op3"}
	sl := l.StreamLabels()
	// Indexed stream labels: only stable, low-cardinality fields.
	if sl["workload"] != "notes" || sl["worker"] != "w1" || sl["box"] != "b1" || len(sl) != 3 {
		t.Errorf("stream labels = %v, want workload/worker/box only", sl)
	}
	if _, ok := sl["instance"]; ok {
		t.Error("instance must NOT be a stream label (cardinality)")
	}
	md := l.Metadata()
	if md["instance"] != "i1" || md["revision"] != "r2" || md["operation"] != "op3" {
		t.Errorf("metadata = %v, want instance/revision/operation", md)
	}
}

type fakePusher struct {
	err     error
	payload []byte
	calls   int
}

func (f *fakePusher) Push(_ context.Context, p []byte) error {
	f.calls++
	if f.err != nil {
		return f.err
	}
	f.payload = append([]byte(nil), p...)
	return nil
}

func TestShipperFlushGroupsAndClears(t *testing.T) {
	p := &fakePusher{}
	s := NewShipper(p, 100)
	// Two instances of the same workload/worker: they share ONE stream (low
	// cardinality); the instance id travels as structured metadata per entry.
	l1 := Labels{Workload: "notes", Instance: "i1", Worker: "w1"}
	l2 := Labels{Workload: "notes", Instance: "i2", Worker: "w1"}
	ldiff := Labels{Workload: "other", Instance: "i3", Worker: "w1"}
	ts := time.Unix(1700000000, 0)
	s.Enqueue(l1, Entry{TS: ts, Line: "a"})
	s.Enqueue(l2, Entry{TS: ts, Line: "b"})
	s.Enqueue(ldiff, Entry{TS: ts, Line: "c"})

	if err := s.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.Pending() != 0 {
		t.Errorf("pending after success = %d, want 0", s.Pending())
	}

	var push lokiPush
	if err := json.Unmarshal(p.payload, &push); err != nil {
		t.Fatal(err)
	}
	if len(push.Streams) != 2 {
		t.Fatalf("got %d streams, want 2 (grouped by workload/worker/box)", len(push.Streams))
	}
	// The "notes" stream has two entries, each carrying its own instance metadata.
	for _, st := range push.Streams {
		if st.Stream["workload"] != "notes" {
			continue
		}
		if len(st.Values) != 2 {
			t.Errorf("notes stream values = %d, want 2", len(st.Values))
		}
		for _, v := range st.Values {
			if len(v) != 3 {
				t.Errorf("entry %v should carry structured metadata (3 elements)", v)
			}
		}
	}
}

func TestShipperKeepsEntriesOnFailure(t *testing.T) {
	p := &fakePusher{err: errors.New("loki down")}
	s := NewShipper(p, 100)
	l := Labels{Workload: "notes", Instance: "i1", Worker: "w1"}
	s.Enqueue(l, Entry{TS: time.Now(), Line: "x"})

	if err := s.Flush(context.Background()); err == nil {
		t.Fatal("expected push error")
	}
	if s.Pending() != 1 {
		t.Errorf("pending after failure = %d, want 1 (retained)", s.Pending())
	}

	// When Loki recovers, the retained entry flushes.
	p.err = nil
	if err := s.Flush(context.Background()); err != nil {
		t.Fatal(err)
	}
	if s.Pending() != 0 {
		t.Errorf("pending after recovery = %d, want 0", s.Pending())
	}
}

func TestShipperDropsOldestWhenFull(t *testing.T) {
	s := NewShipper(&fakePusher{}, 2)
	l := Labels{Workload: "notes", Instance: "i1", Worker: "w1"}
	for i := 0; i < 5; i++ {
		s.Enqueue(l, Entry{TS: time.Now(), Line: "l"})
	}
	if s.Pending() != 2 {
		t.Errorf("pending = %d, want 2 (capped)", s.Pending())
	}
	if s.Dropped() != 3 {
		t.Errorf("dropped = %d, want 3", s.Dropped())
	}
}

func TestHTTPPusher(t *testing.T) {
	var gotPath string
	var gotBody []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		gotPath = r.URL.Path
		gotBody, _ = io.ReadAll(r.Body)
		w.WriteHeader(http.StatusNoContent)
	}))
	defer srv.Close()

	h := HTTPPusher{Endpoint: srv.URL}
	if err := h.Push(context.Background(), []byte(`{"streams":[]}`)); err != nil {
		t.Fatal(err)
	}
	if gotPath != "/loki/api/v1/push" {
		t.Errorf("path = %q", gotPath)
	}
	if string(gotBody) != `{"streams":[]}` {
		t.Errorf("body = %q", gotBody)
	}
}

func TestHTTPPusherError(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusInternalServerError)
	}))
	defer srv.Close()
	h := HTTPPusher{Endpoint: srv.URL}
	if err := h.Push(context.Background(), []byte("{}")); err == nil {
		t.Error("expected error on 500")
	}
}
