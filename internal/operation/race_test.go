package operation

import (
	"errors"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/store"
)

// gateKV pauses the first idempotency-key claim until released, so a test
// can run other requests while one request holds its target lock but has
// not claimed its key yet.
type gateKV struct {
	store.KV
	once    sync.Once
	paused  chan struct{} // closed when the first claim is paused
	release chan struct{}
}

func newGateKV() *gateKV {
	return &gateKV{KV: store.NewMemKV(), paused: make(chan struct{}), release: make(chan struct{})}
}

func (g *gateKV) Put(key string, value []byte, rev int64) (int64, error) {
	if strings.HasPrefix(key, "idempotency/") {
		first := false
		g.once.Do(func() { first = true })
		if first {
			close(g.paused)
			<-g.release
		}
	}
	return g.KV.Put(key, value, rev)
}

type result struct {
	op  Operation
	err error
}

func create(s *Store, r Request) <-chan result {
	ch := make(chan result, 1)
	go func() {
		op, err := s.CreateRequest(r)
		ch <- result{op, err}
	}()
	return ch
}

// A retry that races its original request must never get an operation ID
// that disappears: here the original (box X) loses its key to a request for
// box Y, so the original is discarded and the retry must not return it.
func TestRetryNeverReturnsDiscardedOperation(t *testing.T) {
	kv := newGateKV()
	s := NewStore(kv)
	reqX := Request{Type: "apply-box", Target: "box/x", IdempotencyKey: "k", Fingerprint: "fx", Caller: "ci"}
	reqY := Request{Type: "apply-box", Target: "box/y", IdempotencyKey: "k", Fingerprint: "fy", Caller: "ci"}

	orig := create(s, reqX)
	<-kv.paused // X holds box/x's lock, has not claimed "k"
	retry := create(s, reqX)
	time.Sleep(50 * time.Millisecond) // the retry finds X holding the lock
	if op, err := s.CreateRequest(reqY); err != nil {
		t.Fatalf("Y: %v", err)
	} else if op.Target != "box/y" {
		t.Fatalf("Y got %+v", op)
	}
	close(kv.release) // X now finds "k" taken by Y and discards itself
	o, r := <-orig, <-retry
	for name, res := range map[string]result{"original": o, "retry": r} {
		if res.err == nil {
			if _, err := s.Get(res.op.ID); err != nil {
				t.Errorf("%s got operation %s, which then vanished: %v", name, res.op.ID, err)
			}
		} else if !errors.Is(res.err, ErrIdempotencyMismatch) {
			t.Errorf("%s: %v", name, res.err)
		}
	}
	if r.err == nil && r.op.Target != "box/x" {
		t.Errorf("retry for box/x got %+v", r.op)
	}
}

// A retry arriving while its original holds the lock but has not claimed
// the key yet waits for the claim and returns the original operation.
func TestRetryWaitsForOriginalClaim(t *testing.T) {
	kv := newGateKV()
	s := NewStore(kv)
	req := Request{Type: "apply-box", Target: "box/x", IdempotencyKey: "k", Fingerprint: "fx", Caller: "ci"}
	orig := create(s, req)
	<-kv.paused
	retry := create(s, req)
	time.Sleep(50 * time.Millisecond)
	close(kv.release)
	o, r := <-orig, <-retry
	if o.err != nil || r.err != nil {
		t.Fatalf("original %v, retry %v", o.err, r.err)
	}
	if o.op.ID != r.op.ID {
		t.Errorf("retry got %s, original %s", r.op.ID, o.op.ID)
	}
	if ops, _ := s.List(); len(ops) != 1 {
		t.Errorf("%d operations stored, want 1", len(ops))
	}
}

// An original that died after taking the lock and before claiming its key
// leaves the target busy: the retry gives up instead of waiting forever.
func TestRetryGivesUpOnAbandonedClaim(t *testing.T) {
	defer func(w time.Duration, n int) { claimWait, maxClaimWaits = w, n }(claimWait, maxClaimWaits)
	claimWait, maxClaimWaits = time.Millisecond, 20
	kv := newGateKV()
	s := NewStore(kv)
	req := Request{Type: "apply-box", Target: "box/x", IdempotencyKey: "k", Fingerprint: "fx", Caller: "ci"}
	create(s, req) // stays paused: never claims "k"
	<-kv.paused
	start := time.Now()
	_, err := s.CreateRequest(req)
	if !errors.Is(err, ErrTargetBusy) {
		t.Errorf("retry: %v", err)
	}
	if d := time.Since(start); d > 2*time.Second {
		t.Errorf("retry waited %v", d)
	}
	close(kv.release)
}
