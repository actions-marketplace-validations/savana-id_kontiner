package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strconv"
	"sync"
	"sync/atomic"
	"time"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/volume"
)

// MoveAPI is the part of the master API that a volume move needs.
type MoveAPI interface {
	ReportMoves(ctx context.Context, r api.MoveReports) error
	// SendVolume streams r to the worker that receives the volume. It
	// returns nil once that worker has all of it.
	SendVolume(ctx context.Context, op, name string, attempt int, r io.Reader) error
	// ReceiveVolume is the other side. A stream that was cut ends with an
	// error, not with io.EOF.
	ReceiveVolume(ctx context.Context, op, name string, attempt int) (io.ReadCloser, error)
}

// moveReportEvery is the time between two reports of a running step.
const moveReportEvery = time.Second

// Mover does this worker's steps of volume moves, as the master lists them
// (master.MoveTask). A nil Mover does nothing.
type Mover struct {
	Store  volume.Store
	Snap   volume.Snapshotter
	Stream volume.BtrfsStream
	Node   string
	API    MoveAPI
	Log    io.Writer

	mu   sync.Mutex
	jobs map[moveJob]context.CancelFunc
}

// moveJob identifies a step.
type moveJob struct {
	op, vol, step string
	attempt       int
}

func jobOf(t master.MoveTask) moveJob { return moveJob{t.Operation, t.Volume, t.Step, t.Attempt} }

// Update starts the listed steps and stops the others. A volume's next step
// starts once the one before has stopped.
func (m *Mover) Update(ctx context.Context, epoch int64, tasks []master.MoveTask) {
	if m == nil {
		return
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	listed := map[moveJob]bool{}
	for _, t := range tasks {
		listed[jobOf(t)] = true
	}
	busy := map[string]bool{}
	for j, stop := range m.jobs {
		if !listed[j] {
			stop()
		}
		busy[j.vol] = true
	}
	for _, t := range tasks {
		if busy[t.Volume] {
			continue
		}
		busy[t.Volume] = true
		jctx, cancel := context.WithCancel(ctx)
		if m.jobs == nil {
			m.jobs = map[moveJob]context.CancelFunc{}
		}
		m.jobs[jobOf(t)] = cancel
		go func() {
			m.run(jctx, epoch, t)
			cancel()
			m.mu.Lock()
			defer m.mu.Unlock()
			delete(m.jobs, jobOf(t))
		}()
	}
}

// busy reports whether a step of the move still runs here.
func (m *Mover) busy(op string) bool {
	if m == nil {
		return false
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	for j := range m.jobs {
		if j.op == op {
			return true
		}
	}
	return false
}

func (m *Mover) logf(format string, args ...any) {
	if m.Log != nil {
		fmt.Fprintf(m.Log, "worker: "+format+"\n", args...)
	}
}

// run does one step and reports it until the master no longer lists it.
func (m *Mover) run(ctx context.Context, epoch int64, t master.MoveTask) {
	m.logf("%s", t)
	var work, sent atomic.Int64
	result := make(chan master.MoveReport, 1)
	go func() {
		for {
			r, err := m.step(ctx, t, &work, &sent)
			if err != nil && ctx.Err() == nil {
				m.logf("%s: %v", t, err)
				if t.Step == master.StepConfirm || t.Step == master.StepRelease {
					// There is no way back from these.
					select {
					case <-ctx.Done():
					case <-time.After(2 * time.Second):
						continue
					}
				}
			}
			if err != nil {
				r.Error = err.Error()
			} else {
				r.Done = true
			}
			result <- r
			return
		}
	}()
	tick := time.NewTicker(moveReportEvery)
	defer tick.Stop()
	report := master.MoveReport{}
	ended, reported := false, int64(0)
	for {
		if !ended {
			select {
			case report = <-result:
				ended = true
			case <-tick.C:
			}
		}
		if ctx.Err() == nil {
			now := work.Load()
			report.Operation, report.Volume, report.Step, report.Attempt = t.Operation, t.Volume, t.Step, t.Attempt
			report.Work, report.Sent = now-reported, sent.Load()
			if ended || report.Work > 0 {
				if err := m.API.ReportMoves(ctx, api.MoveReports{ControlPlaneEpoch: epoch, Moves: []master.MoveReport{report}}); err == nil {
					reported = now
				} else if ctx.Err() == nil {
					m.logf("%s: report: %v", t, err)
				}
			}
		}
		if ended {
			select {
			case <-ctx.Done():
				return
			case <-tick.C:
			}
		}
	}
}

func (m *Mover) step(ctx context.Context, t master.MoveTask, work, sent *atomic.Int64) (r master.MoveReport, err error) {
	read := func(n int64) { work.Add(n) }
	switch t.Step {
	case master.StepCheckSource:
		v, size, err := m.Store.CheckSource(ctx, t.Volume)
		return master.MoveReport{ID: v.ID, CreatedAt: v.CreatedAt, Generation: v.Generation, SizeBytes: size}, err
	case master.StepCheckTarget:
		r.FreeBytes, err = m.Store.CheckDestination(t.Volume)
		return r, err
	case master.StepSend:
		snap, err := m.Store.StartSend(ctx, m.Snap, t.Volume, t.Operation)
		if err != nil {
			return r, err
		}
		// Read once for the digest and once to send, at the same time: the
		// second finds most of it in memory.
		type digest struct {
			sum string
			err error
		}
		dctx, stop := context.WithCancel(ctx)
		defer stop()
		sum := make(chan digest, 1)
		go func() {
			s, err := volume.DigestVolume(dctx, snap, read)
			sum <- digest{s, err}
		}()
		err = volume.BtrfsReplicator{Stream: m.Stream, Channel: func(ctx context.Context, rd io.Reader, _, _ string) error {
			return m.API.SendVolume(ctx, t.Operation, t.Volume, t.Attempt, counted{rd, func(n int64) { sent.Add(n); work.Add(n) }})
		}}.Replicate(ctx, snap, "")
		if err != nil {
			stop()
			<-sum
			return r, err
		}
		d := <-sum
		r.Digest = d.sum
		return r, d.err
	case master.StepReceive:
		staging, base, err := m.Store.StartReceive(ctx, t.Volume, t.Operation)
		if err != nil {
			return r, err
		}
		body, err := m.API.ReceiveVolume(ctx, t.Operation, t.Volume, t.Attempt)
		if err != nil {
			return r, err
		}
		defer body.Close()
		cut := &cutReader{r: counted{body, read}}
		if err := m.Stream.ReceiveInto(ctx, cut, staging, base); err != nil {
			return r, err
		}
		// btrfs may have what it needs before the stream ends.
		if _, err := io.Copy(io.Discard, cut); err != nil {
			return r, err
		}
		if cut.err != nil {
			return r, cut.err
		}
		r.Digest, err = volume.DigestVolume(ctx, staging, read)
		return r, err
	case master.StepInstall:
		return r, m.Store.Install(t.Volume, t.Operation, m.Node, t.ID, t.Generation, volume.Volume{CreatedAt: t.CreatedAt})
	case master.StepConfirm:
		return r, m.Store.ConfirmMove(t.Volume, t.Generation)
	case master.StepRelease:
		return r, m.Store.EndSend(ctx, m.Snap, t.Volume, t.Operation)
	}
	return r, fmt.Errorf("this worker does not know the step %q: upgrade it", t.Step)
}

type counted struct {
	r io.Reader
	n func(int64)
}

func (c counted) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	c.n(int64(n))
	return n, err
}

// cutReader remembers an error other than the end of the stream.
type cutReader struct {
	r   io.Reader
	err error
}

func (c *cutReader) Read(p []byte) (int, error) {
	n, err := c.r.Read(p)
	if err != nil && !errors.Is(err, io.EOF) {
		c.err = err
	}
	return n, err
}

// ReportMoves reports how far this worker's steps are.
func (m *Master) ReportMoves(ctx context.Context, r api.MoveReports) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	return call(ctx, m.HTTP, http.MethodPost, m.nodeURL("/moves"), b, nil)
}

// SendVolume streams a volume to the worker that receives it.
func (m *Master) SendVolume(ctx context.Context, op, name string, attempt int, r io.Reader) error {
	resp, err := m.moveData(ctx, http.MethodPost, op, name, attempt, r)
	if err != nil {
		return err
	}
	return resp.Body.Close()
}

// ReceiveVolume streams a volume from the worker that sends it.
func (m *Master) ReceiveVolume(ctx context.Context, op, name string, attempt int) (io.ReadCloser, error) {
	resp, err := m.moveData(ctx, http.MethodGet, op, name, attempt, nil)
	if err != nil {
		return nil, err
	}
	return resp.Body, nil
}

// moveData has no timeout: the master gives up a transfer that stalls, and
// then ctx ends.
func (m *Master) moveData(ctx context.Context, method, op, name string, attempt int, body io.Reader) (*http.Response, error) {
	u := m.nodeURL("/moves/" + url.PathEscape(op) + "/" + url.PathEscape(name) + "/data?attempt=" + strconv.Itoa(attempt))
	req, err := http.NewRequestWithContext(ctx, method, u, body)
	if err != nil {
		return nil, err
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/octet-stream")
	}
	resp, err := (&http.Client{Transport: m.HTTP.Transport, CheckRedirect: noRedirect}).Do(req)
	if err != nil {
		return nil, err
	}
	if resp.StatusCode/100 != 2 {
		defer resp.Body.Close()
		return nil, apiError(resp)
	}
	return resp, nil
}
