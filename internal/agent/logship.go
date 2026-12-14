package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"sync"
	"time"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/logship"
	"github.com/savana-id/kontiner/internal/master"
)

// LogShipper sends every local instance's retained logs to the cluster's
// Loki (installed by kt setup-monitoring) without kt worker ship-logs. The
// master names Loki's NodePort in the assignment list; the worker reaches it
// on its own loopback. Each instance resumes from its checkpoint
// (<data-dir>/instances/<id>/logs/loki-checkpoint.json), so a restart or a
// Loki outage only delays delivery while the logs are still retained.
type LogShipper struct {
	Dir      string // <data-dir>/instances
	Node     string
	Log      io.Writer
	Client   *http.Client
	Interval time.Duration
	// Endpoint overrides the Loki base URL (tests).
	Endpoint string

	mu       sync.Mutex
	port     int
	items    []master.Assignment
	reported string
}

// maxBatchesPerRound bounds one instance's share of a round, so a chatty
// instance cannot starve the others.
const maxBatchesPerRound = 16

// Update takes the latest assignment list (called by the Syncer).
func (l *LogShipper) Update(list api.AssignmentList) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.port = 0
	if list.Logs != nil {
		l.port = list.Logs.LokiNodePort
	}
	l.items = append(l.items[:0], list.Items...)
}

// Run ships every Interval until ctx ends.
func (l *LogShipper) Run(ctx context.Context) {
	if l.Interval <= 0 {
		l.Interval = 5 * time.Second
	}
	t := time.NewTicker(l.Interval)
	defer t.Stop()
	for {
		l.report(l.Ship(ctx))
		select {
		case <-ctx.Done():
			return
		case <-t.C:
		}
	}
}

func (l *LogShipper) report(err error) {
	msg := ""
	if err != nil {
		msg = err.Error()
	}
	if msg == l.reported || l.Log == nil {
		return
	}
	if msg == "" {
		fmt.Fprintln(l.Log, "worker: shipping logs to Loki")
	} else {
		fmt.Fprintln(l.Log, "worker: log shipping:", msg)
	}
	l.reported = msg
}

// Ship runs one round: every assigned instance's new log lines, in bounded
// batches. It does nothing while the cluster has no Loki.
func (l *LogShipper) Ship(ctx context.Context) error {
	l.mu.Lock()
	port, items := l.port, append([]master.Assignment(nil), l.items...)
	l.mu.Unlock()
	endpoint := l.Endpoint
	if endpoint == "" {
		if port == 0 {
			return nil
		}
		endpoint = "http://127.0.0.1:" + strconv.Itoa(port)
	}
	client := l.Client
	if client == nil {
		client = &http.Client{Timeout: 10 * time.Second}
	}
	pusher := logship.HTTPPusher{Endpoint: endpoint, Client: client}
	var errs []string
	for _, a := range items {
		if !validInstanceID(a.InstanceID) {
			continue
		}
		dir := filepath.Join(l.Dir, a.InstanceID, "logs")
		if _, err := os.Stat(dir); errors.Is(err, os.ErrNotExist) {
			continue // not started here yet
		}
		r := logship.Replay{Dir: dir, Pusher: pusher, Labels: logship.Labels{
			Workload: a.Workload, Instance: a.InstanceID, Worker: l.Node, Box: a.Box,
			Revision: strconv.FormatInt(a.RevisionNum, 10),
		}}
		for range maxBatchesPerRound {
			n, _, err := r.Batch(ctx)
			if err != nil {
				errs = append(errs, fmt.Sprintf("%s: %v", a.InstanceID, err))
				break
			}
			if n == 0 {
				break
			}
		}
	}
	if len(errs) > 0 {
		sort.Strings(errs)
		return fmt.Errorf("%d instance(s) not shipped: %v", len(errs), errs)
	}
	return nil
}
