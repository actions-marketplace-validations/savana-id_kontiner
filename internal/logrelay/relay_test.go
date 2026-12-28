package logrelay

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestAskTakeDeliver(t *testing.T) {
	var r Relay
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()

	go func() {
		reqs := r.Take(ctx, "w1")
		if len(reqs) != 1 || reqs[0].Limit != 10 || reqs[0].ID == "" {
			t.Errorf("take = %+v", reqs)
			return
		}
		ok := r.Deliver("w1", Reply{ID: reqs[0].ID, Instances: []InstanceLogs{
			{Instance: "a", Lines: []string{"x"}},
			{Instance: "not-asked", Lines: []string{"leak"}},
		}})
		if !ok {
			t.Error("deliver refused")
		}
		if r.Deliver("w1", Reply{ID: reqs[0].ID}) {
			t.Error("second deliver accepted")
		}
	}()
	rep, err := r.Ask(ctx, "w1", Request{Instances: []string{"a"}, Limit: 10})
	if err != nil {
		t.Fatal(err)
	}
	out := rep.Instances
	if len(out) != 1 || out[0].Instance != "a" || out[0].Lines[0] != "x" {
		t.Fatalf("answer = %+v", out)
	}
}

func TestOtherNodeCannotAnswer(t *testing.T) {
	var r Relay
	ctx, cancel := context.WithTimeout(context.Background(), 200*time.Millisecond)
	defer cancel()
	go func() {
		reqs := r.Take(ctx, "w1")
		if len(reqs) == 1 && r.Deliver("w2", Reply{ID: reqs[0].ID}) {
			t.Error("w2 answered w1's request")
		}
	}()
	if _, err := r.Ask(ctx, "w1", Request{Instances: []string{"a"}}); !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("err = %v, want deadline", err)
	}
	if len(r.calls) != 0 {
		t.Fatal("expired request kept")
	}
}

func TestTakeTimesOutAndRequestsGoOnce(t *testing.T) {
	var r Relay
	ctx, cancel := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel()
	if got := r.Take(ctx, "w1"); got != nil {
		t.Fatalf("take with nothing waiting = %+v", got)
	}

	askCtx, stop := context.WithCancel(context.Background())
	defer stop()
	go r.Ask(askCtx, "w1", Request{Instances: []string{"a"}})
	first := r.Take(context.Background(), "w1")
	if len(first) != 1 {
		t.Fatalf("first take = %+v", first)
	}
	short, cancel2 := context.WithTimeout(context.Background(), 50*time.Millisecond)
	defer cancel2()
	if got := r.Take(short, "w1"); got != nil {
		t.Fatalf("request handed out twice: %+v", got)
	}
}

func TestExecReplyOnlyForExecRequests(t *testing.T) {
	var r Relay
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	answer := func() {
		reqs := r.Take(ctx, "w1")
		if len(reqs) != 1 {
			t.Errorf("take = %+v", reqs)
			return
		}
		r.Deliver("w1", Reply{ID: reqs[0].ID, Exec: &ExecResult{ExitCode: 3, Stdout: []byte("hi")}})
	}
	go answer()
	rep, err := r.Ask(ctx, "w1", Request{Instances: []string{"a"}, Exec: &ExecRequest{Instance: "a", Command: []string{"true"}}})
	if err != nil || rep.Exec == nil || rep.Exec.ExitCode != 3 || string(rep.Exec.Stdout) != "hi" {
		t.Fatalf("exec reply = %+v, %v", rep, err)
	}
	// A log request never carries an exec result the worker made up.
	go answer()
	rep, err = r.Ask(ctx, "w1", Request{Instances: []string{"a"}, Limit: 1})
	if err != nil || rep.Exec != nil {
		t.Fatalf("log reply = %+v, %v", rep, err)
	}
}

// asked sends n requests to w1 and returns their outcomes.
func asked(t *testing.T, r *Relay, n int) <-chan error {
	t.Helper()
	out := make(chan error, n)
	for range n {
		go func() {
			_, err := r.Ask(t.Context(), "w1", Request{Instances: []string{"a"}, Exec: &ExecRequest{}})
			out <- err
		}()
	}
	for {
		r.mu.Lock()
		waiting := len(r.calls)
		r.mu.Unlock()
		if waiting >= n {
			return out
		}
		time.Sleep(time.Millisecond)
	}
}

func outcomeOf(t *testing.T, c <-chan error) error {
	t.Helper()
	select {
	case err := <-c:
		return err
	case <-time.After(5 * time.Second):
		t.Fatal("the caller still waits")
		return nil
	}
}

func TestBrokenPollTakesNothing(t *testing.T) {
	var r Relay
	res := asked(t, &r, 1)
	gone, cancel := context.WithCancel(t.Context())
	cancel()
	if got := r.TakeAfter(gone, "w1", nil); got != nil {
		t.Fatalf("a broken poll took %+v", got)
	}
	got := r.TakeAfter(t.Context(), "w1", nil)
	if len(got) != 1 || !r.Deliver("w1", Reply{ID: got[0].ID, Exec: &ExecResult{}}) {
		t.Fatalf("next poll = %+v", got)
	}
	if err := outcomeOf(t, res); err != nil {
		t.Error(err)
	}
}

// The master can notice late that a connection broke. The worker has polled
// again by then, and only that poll reaches it.
func TestOnlyNewestPollTakes(t *testing.T) {
	var r Relay
	octx, stop := context.WithCancel(t.Context())
	old, next := make(chan []Request, 1), make(chan []Request, 1)
	polls := func(n int) {
		for {
			r.mu.Lock()
			now := len(r.polls["w1"])
			r.mu.Unlock()
			if now == n {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}
	go func() { old <- r.Take(octx, "w1") }()
	polls(1)
	go func() { next <- r.Take(t.Context(), "w1") }()
	polls(2)
	asked(t, &r, 1)
	select {
	case got := <-next:
		if len(got) != 1 {
			t.Errorf("newest poll = %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Error("the newest poll got nothing")
	}
	stop()
	if got := <-old; got != nil {
		t.Errorf("old poll took %+v", got)
	}
	if len(r.polls) != 0 {
		t.Errorf("ended polls kept: %+v", r.polls)
	}
}

// A poll whose connection is broken can also reach the master after the
// worker's next one. The next one gets the requests once that is noticed. A
// request given to the broken one before that is soon known to be lost.
func TestBrokenPollArrivesLate(t *testing.T) {
	var r Relay
	good := make(chan []Request, 1)
	waitFor := func(n int) {
		for {
			r.mu.Lock()
			now := len(r.polls["w1"])
			r.mu.Unlock()
			if now == n {
				return
			}
			time.Sleep(time.Millisecond)
		}
	}
	go func() { good <- r.TakeAfter(t.Context(), "w1", nil) }()
	waitFor(1)
	bctx, broken := context.WithCancel(t.Context())
	go r.TakeAfter(bctx, "w1", nil)
	waitFor(2)
	res := asked(t, &r, 1) // the broken poll takes it
	select {
	case got := <-good:
		if got != nil {
			t.Fatalf("given out twice: %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("the waiting poll was not ended")
	}
	broken()
	go func() { good <- r.TakeAfter(t.Context(), "w1", nil) }() // the worker polls again
	if err := outcomeOf(t, res); !errors.Is(err, ErrLost) {
		t.Errorf("err = %v, want ErrLost", err)
	}

	bctx, broken = context.WithCancel(t.Context())
	waitFor(1)
	go r.TakeAfter(bctx, "w1", nil)
	waitFor(2)
	broken()
	waitFor(1)
	asked(t, &r, 1)
	select {
	case got := <-good:
		if len(got) != 1 {
			t.Errorf("good poll = %+v", got)
		}
	case <-time.After(5 * time.Second):
		t.Error("the good poll got nothing")
	}
}

func TestLostAndConfirmed(t *testing.T) {
	var r Relay
	res := asked(t, &r, 1)
	poll := func(received ...string) []Request {
		ctx, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
		defer cancel()
		return r.TakeAfter(ctx, "w1", received)
	}
	first := poll()
	if len(first) != 1 {
		t.Fatalf("first poll = %+v", first)
	}
	// Received, and still running at the polls after that.
	if got := append(poll(first[0].ID), poll()...); got != nil {
		t.Fatalf("given out again: %+v", got)
	}
	select {
	case err := <-res:
		t.Fatalf("ended early: %v", err)
	default:
	}
	if !r.Deliver("w1", Reply{ID: first[0].ID, Exec: &ExecResult{}}) {
		t.Fatal("deliver refused")
	}
	if err := outcomeOf(t, res); err != nil {
		t.Fatal(err)
	}

	res = asked(t, &r, 1)
	lost := poll()
	if len(lost) != 1 {
		t.Fatalf("poll = %+v", lost)
	}
	if got := poll(first[0].ID); got != nil { // names only the older one
		t.Fatalf("a lost request was given out again: %+v", got)
	}
	if err := outcomeOf(t, res); !errors.Is(err, ErrLost) {
		t.Errorf("err = %v, want ErrLost", err)
	}
	if r.Deliver("w1", Reply{ID: lost[0].ID, Exec: &ExecResult{}}) {
		t.Error("an answer to a lost request was accepted")
	}

	// A worker too old to say what it received, and another worker's poll,
	// do not end a request.
	res = asked(t, &r, 1)
	short, cancel := context.WithTimeout(t.Context(), 30*time.Millisecond)
	defer cancel()
	kept := r.Take(short, "w1")
	r.Take(short, "w1")
	r.TakeAfter(short, "w2", nil)
	if len(kept) != 1 || !r.Deliver("w1", Reply{ID: kept[0].ID, Exec: &ExecResult{}}) {
		t.Fatalf("older worker: %+v", kept)
	}
	if err := outcomeOf(t, res); err != nil {
		t.Error(err)
	}
}
