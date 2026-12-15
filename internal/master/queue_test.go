package master

import (
	"context"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func TestQueueDedupAndOrder(t *testing.T) {
	q := newQueue()
	for _, k := range []string{"a", "b", "a", "c", "b"} {
		q.Add(k)
	}
	if q.Len() != 3 {
		t.Fatalf("len %d, want 3 (each key once)", q.Len())
	}
	for _, want := range []string{"a", "b", "c"} {
		if k, _ := q.Get(); k != want {
			t.Errorf("got %q, want %q (first added, first out)", k, want)
		}
	}
}

func TestQueueOneWorkerPerKey(t *testing.T) {
	q := newQueue()
	q.Add("a")
	k, _ := q.Get()
	q.Add("a") // while processing: not handed out again yet
	if q.Len() != 0 {
		t.Fatal("a key being processed was queued for another worker")
	}
	q.Add("a") // twice: still once
	q.Done(k)
	if q.Len() != 1 {
		t.Fatalf("added during processing: len %d after Done, want 1", q.Len())
	}
}

func TestQueueAddAfterAndBackoff(t *testing.T) {
	q := newQueue()
	q.AddAfter("a", 20*time.Millisecond)
	q.AddAfter("a", time.Hour) // a sooner add is already pending
	if q.Len() != 0 {
		t.Fatal("delayed key queued at once")
	}
	time.Sleep(60 * time.Millisecond)
	if q.Len() != 1 {
		t.Fatal("delayed key not queued")
	}
	q.Get()
	q.Done("a")
	q.AddAfter("b", time.Hour)
	q.Add("b") // due now: the delayed add is replaced
	if q.Len() != 1 {
		t.Fatal("Add did not override a pending AddAfter")
	}
	var got []time.Duration
	for range 5 {
		got = append(got, q.Backoff("x", time.Second, 5*time.Second))
	}
	want := []time.Duration{time.Second, 2 * time.Second, 4 * time.Second, 5 * time.Second, 5 * time.Second}
	for i := range want {
		if got[i] != want[i] {
			t.Errorf("backoff %v, want %v", got, want)
			break
		}
	}
	q.Forget("x")
	if d := q.Backoff("x", time.Second, 5*time.Second); d != time.Second {
		t.Errorf("after Forget: %s", d)
	}
}

// Workers run keys in parallel, never one key twice at once, and stop on
// cancel.
func TestQueueWorkers(t *testing.T) {
	q := newQueue()
	ctx, cancel := context.WithCancel(context.Background())
	var running, peak, done atomic.Int32
	var mu sync.Mutex
	busy := map[string]bool{}
	finished := make(chan struct{})
	go func() {
		q.runWorkers(ctx, 4, func(key string) {
			mu.Lock()
			if busy[key] {
				t.Errorf("key %s processed by two workers", key)
			}
			busy[key] = true
			mu.Unlock()
			n := running.Add(1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			time.Sleep(5 * time.Millisecond)
			running.Add(-1)
			mu.Lock()
			busy[key] = false
			mu.Unlock()
			done.Add(1)
		})
		close(finished)
	}()
	for i := range 40 {
		q.Add(string(rune('a' + i%8))) // 8 keys, re-added while busy
		time.Sleep(time.Millisecond)
	}
	deadline := time.Now().Add(5 * time.Second)
	for q.Len() > 0 && time.Now().Before(deadline) {
		time.Sleep(5 * time.Millisecond)
	}
	cancel()
	<-finished
	if p := peak.Load(); p < 2 || p > 4 {
		t.Errorf("peak concurrency %d, want 2–4", p)
	}
	if done.Load() < 8 {
		t.Errorf("only %d keys processed", done.Load())
	}
}
