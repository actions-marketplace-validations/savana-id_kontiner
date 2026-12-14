// Package logrelay carries log requests from the master's API to workers and
// their answers back. Workers only connect out to the master, never the
// other way, so a worker long-polls for the requests addressed to its node,
// reads the logs from its own disk, and posts them back; the API caller
// waits for that answer. Everything is in memory: a request exists only
// while its caller waits for it.
package logrelay

import (
	"context"
	"crypto/rand"
	"encoding/hex"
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
}

type call struct {
	node     string
	req      Request
	taken    bool
	answered bool
	done     chan []InstanceLogs
}

// Relay matches requests to answers. The zero value is ready to use.
type Relay struct {
	mu    sync.Mutex
	calls map[string]*call         // by request ID
	wake  map[string]chan struct{} // per node; closed when a request arrives
}

func (r *Relay) init() {
	if r.calls == nil {
		r.calls = map[string]*call{}
		r.wake = map[string]chan struct{}{}
	}
}

// Ask sends req to node and waits for the answer until ctx ends. The
// request's ID is assigned here.
func (r *Relay) Ask(ctx context.Context, node string, req Request) ([]InstanceLogs, error) {
	req.ID = newID()
	c := &call{node: node, req: req, done: make(chan []InstanceLogs, 1)}
	r.mu.Lock()
	r.init()
	r.calls[req.ID] = c
	if ch, ok := r.wake[node]; ok {
		close(ch)
		delete(r.wake, node)
	}
	r.mu.Unlock()
	defer func() {
		r.mu.Lock()
		delete(r.calls, req.ID)
		r.mu.Unlock()
	}()
	select {
	case out := <-c.done:
		return out, nil
	case <-ctx.Done():
		return nil, ctx.Err()
	}
}

// Take returns the requests waiting for node, each only once. With none
// waiting it blocks until one arrives or ctx ends (then it returns nil).
func (r *Relay) Take(ctx context.Context, node string) []Request {
	for {
		r.mu.Lock()
		r.init()
		var out []Request
		for _, c := range r.calls {
			if c.node == node && !c.taken {
				c.taken = true
				out = append(out, c.req)
			}
		}
		if len(out) > 0 {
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
	out := make([]InstanceLogs, 0, len(rep.Instances))
	for _, il := range rep.Instances {
		if slices.Contains(c.req.Instances, il.Instance) {
			out = append(out, il)
		}
	}
	c.done <- out // buffered: never blocks, and only one answer is sent
	return true
}

func newID() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}
