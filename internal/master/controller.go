package master

import (
	"context"
	"fmt"
	"io"
	"sync"
	"time"
)

// Controller runs the master's control loops. Box operations go through a
// work queue keyed by Box name and processed by a fixed pool of workers:
// different Boxes roll out in parallel, one Box never by two workers at
// once, and a Box is only looked at when something happened to it (an
// apply, a delete, an abort, an instance status change) or when its
// rollout asked to be looked at again. Cluster-wide tasks (ingress
// configuration, cron jobs, forgetting stopped instances) run on their own
// loop. A periodic resync queues every Box with an operation in progress,
// so nothing depends on an event alone (after a restart, too).
//
// The queue holds only Box names; the state is in the store, so a master
// that restarts simply queues every open Box again.
type Controller struct {
	M *Master
	// Workers is how many Boxes are reconciled at once (default 8).
	Workers int
	// Interval paces the cluster-wide tasks and how soon a rollout in
	// progress is looked at again (default 2s).
	Interval time.Duration
	// Resync queues every open Box this often (default 15 Intervals).
	Resync time.Duration
	// ScaleInterval paces the horizontal autoscaler (default 15s).
	ScaleInterval time.Duration
	// AgentInterval paces bringing plugin agents in line with the
	// registered plugins (default 5s).
	AgentInterval time.Duration
	// Log receives errors, each distinct message once in a row.
	Log io.Writer
	// Now is the clock (tests).
	Now func() time.Time

	q       *queue
	logMu   sync.Mutex
	lastLog map[string]string
}

// Run blocks until ctx ends.
func (c *Controller) Run(ctx context.Context) {
	if c.Workers <= 0 {
		c.Workers = 8
	}
	if c.Interval <= 0 {
		c.Interval = 2 * time.Second
	}
	if c.Resync <= 0 {
		c.Resync = 15 * c.Interval
	}
	if c.Log == nil {
		c.Log = io.Discard
	}
	if c.Now == nil {
		c.Now = time.Now
	}
	if c.ScaleInterval <= 0 {
		c.ScaleInterval = 15 * time.Second
	}
	if c.AgentInterval <= 0 {
		c.AgentInterval = 5 * time.Second
	}
	c.q, c.lastLog = newQueue(), map[string]string{}
	kick := c.q.Add
	c.M.kick.Store(&kick)
	defer c.M.kick.Store(nil)

	c.resync()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		c.q.runWorkers(ctx, c.Workers, c.process)
	}()

	tick := time.NewTicker(c.Interval)
	defer tick.Stop()
	lastResync, lastScale, lastAgents := c.Now(), c.Now(), time.Time{}
	for {
		select {
		case <-ctx.Done():
			wg.Wait()
			return
		case <-tick.C:
		}
		now := c.Now()
		err := c.M.refreshIngress()
		if cerr := c.M.reconcileCluster(now); cerr != nil {
			err = cerr
		}
		c.report("cluster", err)
		if now.Sub(lastScale) >= c.ScaleInterval {
			c.report("autoscale", c.M.ScaleWorkloads(now))
			lastScale = now
		}
		if now.Sub(lastAgents) >= c.AgentInterval {
			c.report("plugin agents", c.M.SyncAgents())
			lastAgents = now
		}
		if now.Sub(lastResync) >= c.Resync {
			c.resync()
			lastResync = now
		}
	}
}

// resync queues every Box with an operation in progress.
func (c *Controller) resync() {
	boxes, err := c.M.OpenBoxes()
	c.report("resync", err)
	for _, b := range boxes {
		c.q.Add(b)
	}
}

// process reconciles one Box and decides when to look at it again.
func (c *Controller) process(box string) {
	more, err := c.M.ReconcileBox(box, c.Now())
	c.report("box/"+box, err)
	switch {
	case err != nil:
		c.q.AddAfter(box, c.q.Backoff(box, c.Interval, time.Minute))
	case more:
		c.q.Forget(box)
		c.q.AddAfter(box, c.Interval)
	default:
		c.q.Forget(box)
	}
}

// report logs err once per source until it changes.
func (c *Controller) report(source string, err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	c.logMu.Lock()
	defer c.logMu.Unlock()
	if msg != "" && c.lastLog[source] != msg {
		fmt.Fprintf(c.Log, "controller: %s: %s\n", source, msg)
	}
	if msg == "" {
		delete(c.lastLog, source)
	} else {
		c.lastLog[source] = msg
	}
}
