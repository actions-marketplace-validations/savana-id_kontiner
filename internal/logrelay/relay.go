// Package logrelay carries log and exec requests from the master's API to
// workers and their answers back. Workers only connect out to the master, never the
// other way, so a worker long-polls for the requests addressed to its node,
// reads the logs from its own disk, and posts them back; the API caller
// waits for that answer. Everything is in memory: a request exists only
// while its caller waits for it.
package logrelay

import (
	"context"
	"crypto/rand"
	"encoding/hex"
	"errors"
	"slices"
	"sync"
)

// Request asks a worker for the recent logs of some of its instances.
type Request struct {
	ID        string   `json:"id"`
	Instances []string `json:"instances"`
	// Limit is the most lines to return per instance (the newest ones).
	Limit int `json:"limit"`
	// SinceSeconds, when positive, drops lines older than that many seconds
	// before the worker's current time.
	SinceSeconds int64 `json:"sinceSeconds,omitempty"`
	// Exec, when set, asks the worker to run a command in one instance
	// (kt exec) instead of reading logs. Instances then names just it.
	Exec *ExecRequest `json:"exec,omitempty"`
	// Session, when set, announces an interactive kt exec session (-i/-t):
	// the worker attaches to it on the master instead of replying.
	// Instances names its instance, so a worker that predates sessions
	// answers with logs, which tells the master it cannot run them.
	Session *SessionRequest `json:"session,omitempty"`
}

// SessionRequest names a session waiting on the master for its worker.
type SessionRequest struct {
	ID string `json:"id"`
}

// ExecRequest runs Command in Instance, without a terminal or stdin.
type ExecRequest struct {
	Instance string   `json:"instance"`
	Command  []string `json:"command"`
	// TimeoutSeconds bounds the command; the worker stops it after that.
	TimeoutSeconds int `json:"timeoutSeconds"`
}

// ExecResult is how the command ended. Output is raw bytes (base64 in
// JSON), cut to the worker's limit.
type ExecResult struct {
	ExitCode int    `json:"exitCode"`
	Stdout   []byte `json:"stdout,omitempty"`
	Stderr   []byte `json:"stderr,omitempty"`
	// Truncated reports that output beyond the limit was dropped.
	Truncated bool `json:"truncated,omitempty"`
	// TimedOut reports that the worker stopped the command at its timeout.
	TimedOut bool `json:"timedOut,omitempty"`
	// Error is why the command could not run at all (no such instance).
	Error string `json:"error,omitempty"`
}

// InstanceLogs is one instance's answer: its lines in order, oldest first,
// each as "<RFC3339ms> <stream>: <text>", or why they could not be read.
type InstanceLogs struct {
	Instance string   `json:"instance"`
	Lines    []string `json:"lines"`
	Error    string   `json:"error,omitempty"`
	// Truncated reports that older lines were dropped to fit the reply.
	Truncated bool `json:"truncated,omitempty"`
}

// Reply is a worker's answer to a Request.
type Reply struct {
	ID        string         `json:"id"`
	Instances []InstanceLogs `json:"instances"`
	// Exec answers a Request with Exec set. A worker that predates exec
	// leaves it empty.
	Exec *ExecResult `json:"exec,omitempty"`
}

// ErrLost means that the worker's connection broke while it was given the
// request. The request is not given out again: the worker may have received
// it and stopped before it could say so, and a command must not run twice.
var ErrLost = errors.New("the worker's connection broke while it was given the request")

type call struct {
	node      string
	req       Request
	taken     bool
	confirmed bool // the worker said that it has it
	answered  bool
	done      chan outcome
}

// poll is one connected long poll.
type poll struct {
	// end makes it return without requests, so that the worker polls again
	// and says what it received.
	end bool
}

type outcome struct {
	rep Reply
	err error
}

// Relay matches requests to answers. The zero value is ready to use.
type Relay struct {
	mu    sync.Mutex
	calls map[string]*call         // by request ID
	wake  map[string]chan struct{} // per node; closed when a request arrives
	polls map[string][]*poll       // per node; its connected polls, newest last
}

func (r *Relay) init() {
	if r.calls == nil {
		r.calls = map[string]*call{}
		r.wake = map[string]chan struct{}{}
		r.polls = map[string][]*poll{}
	}
}

// wakeUp lets the polls of node look again. r.mu is held.
func (r *Relay) wakeUp(node string) {
	if ch, ok := r.wake[node]; ok {
		close(ch)
		delete(r.wake, node)
	}
}

// Ask sends req to node and waits for the answer until ctx ends, or for
// ErrLost. The request's ID is assigned here.
func (r *Relay) Ask(ctx context.Context, node string, req Request) (Reply, error) {
	req.ID = newID()
	c := &call{node: node, req: req, done: make(chan outcome, 1)}
	r.mu.Lock()
	r.init()
	r.calls[req.ID] = c
	r.wakeUp(node)
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.calls, req.ID)
		r.mu.Unlock()
	}()
	select {
	case out := <-c.done:
		return out.rep, out.err
	case <-ctx.Done():
		return Reply{}, ctx.Err()
	}
}

// Take returns the requests waiting for node, each only once. With none
// waiting it blocks until one arrives or ctx ends (then it returns nil).
// It is for a worker too old to say what it received: see TakeAfter.
func (r *Relay) Take(ctx context.Context, node string) []Request {
	return r.take(ctx, node, nil, false)
}

// TakeAfter is Take for a worker that says which requests it received with
// its last answered poll. Any other request that it was given is lost, and
// its caller gets ErrLost.
func (r *Relay) TakeAfter(ctx context.Context, node string, received []string) []Request {
	return r.take(ctx, node, received, true)
}

func (r *Relay) take(ctx context.Context, node string, received []string, says bool) []Request {
	r.mu.Lock()
	r.init()
	// A worker polls again only after its last poll ended, whether or not
	// the master has noticed: of those still connected, only the newest
	// reaches it. When that one ends, the one before it is asked instead: a
	// broken poll can also arrive late.
	self := &poll{}
	r.polls[node] = append(r.polls[node], self)
	defer func() {
		r.mu.Lock()
		defer r.mu.Unlock()
		left := slices.DeleteFunc(r.polls[node], func(p *poll) bool { return p == self })
		if r.polls[node] = left; len(left) == 0 {
			delete(r.polls, node)
		} else {
			r.wakeUp(node)
		}
	}()
	for id, c := range r.calls {
		switch {
		case !says || c.node != node || !c.taken || c.confirmed || c.answered:
		case slices.Contains(received, id):
			c.confirmed = true
		default:
			c.answered = true
			c.done <- outcome{err: ErrLost}
		}
	}
	r.mu.Unlock()
	for {
		r.mu.Lock()
		if self.end || ctx.Err() != nil {
			r.mu.Unlock()
			return nil
		}
		polls := r.polls[node]
		newest := polls[len(polls)-1] == self
		var out []Request
		for _, c := range r.calls {
			if c.node == node && !c.taken && newest {
				c.taken = true
				out = append(out, c.req)
			}
		}
		if len(out) > 0 {
			// One of the others may be the poll that reaches the worker.
			for _, p := range polls[:len(polls)-1] {
				p.end = true
			}
			r.mu.Unlock()
			return out
		}
		ch, ok := r.wake[node]
		if !ok {
			ch = make(chan struct{})
			r.wake[node] = ch
		}
		r.mu.Unlock()
		select {
		case <-ch:
		case <-ctx.Done():
			return nil
		}
	}
}

// Deliver hands node's answer to the caller waiting for it. Only the
// instances that were asked for are passed on. It reports false when no
// request with that ID was taken by that node (it expired, or never was).
func (r *Relay) Deliver(node string, rep Reply) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	c, ok := r.calls[rep.ID]
	if !ok || c.node != node || !c.taken || c.answered {
		return false
	}
	c.answered = true
	out := Reply{ID: rep.ID, Instances: make([]InstanceLogs, 0, len(rep.Instances))}
	for _, il := range rep.Instances {
		if slices.Contains(c.req.Instances, il.Instance) {
			out.Instances = append(out.Instances, il)
		}
	}
	if c.req.Exec != nil {
		out.Exec = rep.Exec
	}
	c.done <- outcome{rep: out} // buffered: never blocks, and only one answer is sent
	return true
}

func newID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
