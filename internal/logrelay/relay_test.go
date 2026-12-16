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
