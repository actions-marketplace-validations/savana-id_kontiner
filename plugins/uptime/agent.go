package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"time"

	"github.com/savana-id/kontiner/sdk"
)

// Spec is an UptimeCheck's spec.
type Spec struct {
	URL     string `json:"url"`
	Every   string `json:"every,omitempty"`   // default 30s
	Timeout string `json:"timeout,omitempty"` // default 5s
}

func (s Spec) durations() (every, timeout time.Duration, err error) {
	every, timeout = 30*time.Second, 5*time.Second
	if s.Every != "" {
		if every, err = time.ParseDuration(s.Every); err != nil || every < time.Second {
			return 0, 0, fmt.Errorf("every %q: a duration of at least 1s", s.Every)
		}
	}
	if s.Timeout != "" {
		if timeout, err = time.ParseDuration(s.Timeout); err != nil || timeout <= 0 || timeout > every {
			return 0, 0, fmt.Errorf("timeout %q: a positive duration no longer than every", s.Timeout)
		}
	}
	return every, timeout, nil
}

// Status is what the agent reports for a check.
type Status struct {
	Up          bool      `json:"up"`
	Code        int       `json:"code,omitempty"`
	LatencyMS   int64     `json:"latencyMs"`
	Error       string    `json:"error,omitempty"`
	CheckedAt   time.Time `json:"checkedAt"`
	LastFailure time.Time `json:"lastFailure,omitzero"`
}

// probe fetches url once: up means a 2xx or 3xx answer within timeout.
func probe(ctx context.Context, client *http.Client, url string, timeout time.Duration) Status {
	ctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()
	start := time.Now()
	st := Status{CheckedAt: start.UTC()}
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, url, nil)
	if err == nil {
		var resp *http.Response
		if resp, err = client.Do(req); err == nil {
			_ = resp.Body.Close()
			st.Code = resp.StatusCode
			if resp.StatusCode >= 400 {
				err = errors.New(resp.Status)
			}
		}
	}
	st.LatencyMS = time.Since(start).Milliseconds()
	st.Up = err == nil
	if err != nil {
		st.Error = err.Error()
	}
	return st
}

// reporter sends a check's status to the master.
type reporter func(ctx context.Context, name string, st Status, revision int64) error

// checker runs one goroutine per check of the agent's Box and restarts it
// when the check's spec changes.
type checker struct {
	client *http.Client
	report reporter
	log    *slog.Logger

	mu      sync.Mutex
	running map[string]*run
}

type run struct {
	spec     string
	revision int64
	cancel   context.CancelFunc
	done     chan struct{}
}

func newChecker(report reporter, log *slog.Logger) *checker {
	return &checker{
		// Redirects are answers too; a check names the URL it means.
		client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error { return http.ErrUseLastResponse }},
		report: report, log: log, running: map[string]*run{},
	}
}

// sync makes the running checks match items: it starts new ones, restarts
// changed ones, and stops removed ones.
func (c *checker) sync(ctx context.Context, items []sdk.Object) {
	c.mu.Lock()
	defer c.mu.Unlock()
	want := map[string]sdk.Object{}
	for _, o := range items {
		want[o.Name] = o
	}
	for name, r := range c.running {
		if o, ok := want[name]; !ok || string(o.Spec) != r.spec {
			r.cancel()
			<-r.done
			delete(c.running, name)
		} else {
			r.revision = o.Revision
		}
	}
	for name, o := range want {
		if c.running[name] != nil {
			continue
		}
		rctx, cancel := context.WithCancel(ctx)
		r := &run{spec: string(o.Spec), revision: o.Revision, cancel: cancel, done: make(chan struct{})}
		c.running[name] = r
		go c.loop(rctx, name, o, r)
	}
}

func (c *checker) stop() {
	c.mu.Lock()
	defer c.mu.Unlock()
	for name, r := range c.running {
		r.cancel()
		<-r.done
		delete(c.running, name)
	}
}

func (c *checker) revision(r *run) int64 {
	c.mu.Lock()
	defer c.mu.Unlock()
	return r.revision
}

func (c *checker) loop(ctx context.Context, name string, o sdk.Object, r *run) {
	defer close(r.done)
	var spec Spec
	err := o.DecodeSpec(&spec)
	every, timeout, derr := spec.durations()
	if err == nil {
		err = derr
	}
	if err != nil {
		// The schema already checks the shape; durations are checked here.
		_ = c.report(ctx, name, Status{Error: "invalid spec: " + err.Error(), CheckedAt: time.Now().UTC()}, o.Revision)
		return
	}
	var lastFailure time.Time
	t := time.NewTicker(every)
	defer t.Stop()
	for {
		st := probe(ctx, c.client, spec.URL, timeout)
		if ctx.Err() != nil {
			return
		}
		if !st.Up {
			lastFailure = st.CheckedAt
		}
		st.LastFailure = lastFailure
		if err := c.report(ctx, name, st, c.revision(r)); err != nil && ctx.Err() == nil {
			c.log.Warn("report status", "check", name, "err", err)
		}
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

// runAgent watches the UptimeCheck objects of its Box (the master shows an
// agent no other Box's objects) and probes each.
func runAgent(ctx context.Context, c *sdk.Client, box string, log *slog.Logger) error {
	if box == "" {
		return errors.New("KONTINER_BOX is not set; the agent runs as a plugin's per-Box agent")
	}
	ch := newChecker(func(ctx context.Context, name string, st Status, rev int64) error {
		return c.SetObjectStatus(ctx, Kind, box, name, st, rev)
	}, log)
	defer ch.stop()
	log.Info("agent started", "box", box)
	return c.Watch(ctx, Kind, func(l *sdk.ObjectList) error {
		var mine []sdk.Object
		for _, o := range l.Items {
			if o.Box == box {
				mine = append(mine, o)
			}
		}
		ch.sync(ctx, mine)
		log.Info("checks", "count", len(mine), "version", l.Version)
		return nil
	})
}
