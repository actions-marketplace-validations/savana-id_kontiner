// Package logship ships buffered instance logs to Grafana Loki. It attaches the
// standard Kontiner label set, batches entries into Loki's push format, and
// retries entries when Loki is unreachable. The local log buffer remains
// the source of truth for replay and `kontiner logs`.
package logship

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// ErrMissingLabel means a required label (workload, instance, worker) was empty.
var ErrMissingLabel = errors.New("logship: missing required label")

// Labels is the standard label set attached to every shipped log stream.
type Labels struct {
	Workload  string // required
	Instance  string // required
	Worker    string // required
	Box       string // optional
	Revision  string // optional
	Operation string // optional
}

// Validate requires the identifying labels and rejects values containing
// newlines (which would corrupt the stream grouping and Loki ingestion).
func (l Labels) Validate() error {
	for name, v := range map[string]string{"workload": l.Workload, "instance": l.Instance, "worker": l.Worker} {
		if v == "" {
			return fmt.Errorf("%w: %s", ErrMissingLabel, name)
		}
	}
	all := map[string]string{"workload": l.Workload, "instance": l.Instance, "worker": l.Worker, "box": l.Box, "revision": l.Revision, "operation": l.Operation}
	for _, v := range all {
		if strings.ContainsAny(v, "\n\r") {
			return fmt.Errorf("logship: label value %q contains a newline", v)
		}
	}
	return nil
}

// StreamLabels returns the indexed Loki stream labels. To keep stream
// cardinality low (per the Loki labels guidance), only stable labels are
// indexed: workload, worker, and box. Per-rollout and per-operation identifiers
// live in structured Metadata instead, so a rollout does not create a burst of
// short-lived streams.
func (l Labels) StreamLabels() map[string]string {
	m := map[string]string{
		"workload": l.Workload,
		"worker":   l.Worker,
	}
	if l.Box != "" {
		m["box"] = l.Box
	}
	return m
}

// Metadata returns the per-entry structured metadata: the high-cardinality
// correlation fields that must stay queryable without inflating the index.
func (l Labels) Metadata() map[string]string {
	m := map[string]string{"instance": l.Instance}
	if l.Revision != "" {
		m["revision"] = l.Revision
	}
	if l.Operation != "" {
		m["operation"] = l.Operation
	}
	return m
}

// streamKey is a stable identity for the indexed stream labels, so entries that
// share workload/worker/box group into one Loki stream.
func (l Labels) streamKey() string {
	m := l.StreamLabels()
	names := make([]string, 0, len(m))
	for n := range m {
		names = append(names, n)
	}
	sort.Strings(names)
	var b strings.Builder
	for _, n := range names {
		fmt.Fprintf(&b, "%s=%s\x00", n, m[n])
	}
	return b.String()
}

// Entry is one log line with its timestamp.
type Entry struct {
	TS   time.Time
	Line string
}

// Loki push wire format.
type lokiPush struct {
	Streams []lokiStream `json:"streams"`
}
type lokiStream struct {
	Stream map[string]string `json:"stream"`
	// Values holds [ts, line] or [ts, line, structuredMetadata] per entry.
	Values [][]any `json:"values"`
}

// Pusher delivers a Loki push payload. HTTPPusher is the real implementation.
type Pusher interface {
	Push(ctx context.Context, payload []byte) error
}

// Shipper batches entries and flushes them to Loki, keeping them on failure.
// It is safe for concurrent use: Enqueue and Flush are serialized.
type Shipper struct {
	pusher  Pusher
	max     int
	mu      sync.Mutex
	pending []pendingEntry
	dropped int
}

type pendingEntry struct {
	key    string
	labels map[string]string
	meta   map[string]string
	entry  Entry
}

// NewShipper returns a shipper that buffers up to maxQueued entries before a
// flush. When the buffer is full the oldest entry is dropped (it remains in the
// local log buffer); Dropped counts how many.
func NewShipper(pusher Pusher, maxQueued int) *Shipper {
	if maxQueued <= 0 {
		maxQueued = 10000
	}
	return &Shipper{pusher: pusher, max: maxQueued}
}

// Enqueue validates labels and queues an entry for the next flush.
func (s *Shipper) Enqueue(l Labels, e Entry) error {
	if err := l.Validate(); err != nil {
		return err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pending) >= s.max {
		s.pending = s.pending[1:] // drop oldest; still in the local buffer
		s.dropped++
	}
	s.pending = append(s.pending, pendingEntry{key: l.streamKey(), labels: l.StreamLabels(), meta: l.Metadata(), entry: e})
	return nil
}

// Pending reports how many entries are queued.
func (s *Shipper) Pending() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return len(s.pending)
}

// Dropped reports how many entries were dropped from the ship buffer when full.
func (s *Shipper) Dropped() int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.dropped
}

// Flush pushes all queued entries to Loki as grouped streams. On success the
// queue is cleared; on failure the queue is kept intact so the entries are
// retried on the next flush (no data is lost).
func (s *Shipper) Flush(ctx context.Context) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if len(s.pending) == 0 {
		return nil
	}
	payload, err := buildPayload(s.pending)
	if err != nil {
		return err
	}
	if err := s.pusher.Push(ctx, payload); err != nil {
		return err // keep s.pending for retry
	}
	s.pending = nil
	return nil
}

// buildPayload groups entries by label set (in first-appearance order) and
// encodes the Loki push JSON.
func buildPayload(entries []pendingEntry) ([]byte, error) {
	idx := map[string]int{}
	var streams []lokiStream
	for _, pe := range entries {
		i, ok := idx[pe.key]
		if !ok {
			i = len(streams)
			idx[pe.key] = i
			streams = append(streams, lokiStream{Stream: pe.labels})
		}
		ts := strconv.FormatInt(pe.entry.TS.UTC().UnixNano(), 10)
		val := []any{ts, pe.entry.Line}
		if len(pe.meta) > 0 {
			val = append(val, pe.meta)
		}
		streams[i].Values = append(streams[i].Values, val)
	}
	return json.Marshal(lokiPush{Streams: streams})
}

// HTTPPusher pushes to a Loki instance over HTTP.
type HTTPPusher struct {
	Endpoint string // base URL, e.g. http://loki.svc.kontiner.internal:3100
	Client   *http.Client
}

// Push POSTs payload to Loki's push API.
func (h HTTPPusher) Push(ctx context.Context, payload []byte) error {
	client := h.Client
	if client == nil {
		client = http.DefaultClient
	}
	// A redirect can turn the push into a GET. Only acknowledge a response
	// from the configured ingestion endpoint.
	pushClient := *client
	pushClient.CheckRedirect = func(*http.Request, []*http.Request) error {
		return http.ErrUseLastResponse
	}
	url := strings.TrimRight(h.Endpoint, "/") + "/loki/api/v1/push"
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, url, bytes.NewReader(payload))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := pushClient.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	// Loki acknowledges an accepted push with 204. Its ingestion block can
	// return 260, which is in the 2xx range but did not accept the batch.
	if resp.StatusCode != http.StatusNoContent {
		return fmt.Errorf("logship: loki push returned %s", resp.Status)
	}
	return nil
}
