// Package logbuf is the per-instance local log buffer. Each instance's combined
// stdout/stderr is written to a size-capped, rotating set of files on the worker
// so `kt logs` always has recent output to show, even when the log
// aggregation backend (Loki) is unreachable. Rotation bounds disk use (size
// limit) and keeps a fixed number of segments (retention).
package logbuf

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"
)

// Options configures rotation.
type Options struct {
	MaxSegmentBytes int64 // rotate the active file once it reaches this size
	MaxSegments     int   // total files kept (active + rotated); older are dropped
	MaxLineBytes    int   // longest record written before it is split (InstanceLog)
}

func (o Options) withDefaults() Options {
	if o.MaxSegmentBytes <= 0 {
		o.MaxSegmentBytes = 1 << 20 // 1 MiB
	}
	if o.MaxSegments <= 0 {
		o.MaxSegments = 5
	}
	if o.MaxLineBytes <= 0 {
		o.MaxLineBytes = 16 << 10 // 16 KiB
	}
	return o
}

// scanBuf bounds how large a single line the reader will accept; it must exceed
// any record we write (MaxLineBytes plus the timestamp/stream prefix).
const scanBuf = 4 << 20

// RotatingFile is a byte-capped, rotating append log. It is safe for concurrent
// writers.
type RotatingFile struct {
	mu   sync.Mutex
	dir  string
	name string
	opts Options
	f    *os.File
	size int64
}

// Open opens (creating as needed) a rotating log named name under dir.
func Open(dir, name string, opts Options) (*RotatingFile, error) {
	if err := os.MkdirAll(dir, 0o700); err != nil {
		return nil, err
	}
	r := &RotatingFile{dir: dir, name: name, opts: opts.withDefaults()}
	if err := r.openActive(); err != nil {
		return nil, err
	}
	return r, nil
}

func (r *RotatingFile) segPath(i int) string {
	if i == 0 {
		return filepath.Join(r.dir, r.name+".log")
	}
	return filepath.Join(r.dir, fmt.Sprintf("%s.log.%d", r.name, i))
}

func (r *RotatingFile) openActive() error {
	f, err := os.OpenFile(r.segPath(0), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	info, err := f.Stat()
	if err != nil {
		f.Close()
		return err
	}
	r.f = f
	r.size = info.Size()
	return nil
}

// Write appends p, rotating first if the active segment is non-empty and would
// exceed MaxSegmentBytes.
func (r *RotatingFile) Write(p []byte) (int, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.size > 0 && r.size+int64(len(p)) > r.opts.MaxSegmentBytes {
		if err := r.rotate(); err != nil {
			return 0, err
		}
	}
	n, err := r.f.Write(p)
	r.size += int64(n)
	return n, err
}

// rotate shifts name.log -> name.log.1 -> ... dropping the oldest beyond
// MaxSegments, then starts a fresh active segment. With MaxSegments == 1 there
// is nowhere to shift to, so the single segment is replaced. Replay readers
// with an open handle can still finish reading the previous segment.
func (r *RotatingFile) rotate() error {
	if err := r.f.Close(); err != nil {
		return err
	}
	if r.opts.MaxSegments <= 1 {
		f, err := os.CreateTemp(r.dir, ".rotate-log-*")
		if err != nil {
			return err
		}
		if err := os.Rename(f.Name(), r.segPath(0)); err != nil {
			f.Close()
			os.Remove(f.Name())
			return err
		}
		r.f = f
		r.size = 0
		return nil
	}
	for i := r.opts.MaxSegments - 1; i >= 1; i-- {
		src := r.segPath(i - 1)
		if _, err := os.Stat(src); err != nil {
			continue
		}
		if err := os.Rename(src, r.segPath(i)); err != nil {
			return err
		}
	}
	return r.openActive()
}

// Close closes the active segment.
func (r *RotatingFile) Close() error {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.f == nil {
		return nil
	}
	err := r.f.Close()
	r.f = nil
	return err
}

// Lines returns the last max lines across all segments, oldest first. max <= 0
// returns all retained lines.
func (r *RotatingFile) Lines(max int) ([]string, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	var paths []string
	// Oldest segment has the highest index; the active file (0) is newest.
	for i := r.opts.MaxSegments - 1; i >= 0; i-- {
		paths = append(paths, r.segPath(i))
	}
	return readLines(paths, max)
}

// InstanceSegments lists the retained instance log files, oldest first.
func InstanceSegments(dir string) ([]string, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, err
	}
	byOrder := make(map[int]string)
	var orders []int
	for _, entry := range entries {
		if !entry.Type().IsRegular() {
			continue
		}
		name, order := entry.Name(), 0
		if name != "console.log" {
			suffix, ok := strings.CutPrefix(name, "console.log.")
			if !ok {
				continue
			}
			order, err = strconv.Atoi(suffix)
			if err != nil || order <= 0 || strconv.Itoa(order) != suffix {
				continue
			}
		}
		byOrder[order] = filepath.Join(dir, name)
		orders = append(orders, order)
	}
	sort.Sort(sort.Reverse(sort.IntSlice(orders)))
	paths := make([]string, 0, len(orders))
	for _, order := range orders {
		paths = append(paths, byOrder[order])
	}
	return paths, nil
}

// ErrUnstableSegments means the writer kept rotating while a reader tried to
// take a consistent snapshot of the segments.
var ErrUnstableSegments = errors.New("logbuf: segments rotated repeatedly during read")

// snapshotAttempts bounds how often ReadInstanceTail retries after observing a
// rotation between listing and opening the segments.
const snapshotAttempts = 5

// beforeOpenHook is a test seam called after listing segments and before
// opening them, so tests can inject a rotation at the racy moment.
var beforeOpenHook func()

// ReadInstanceTail reads retained console logs without opening or creating a
// writer. A writer in another process may rotate (rename) segments at any time,
// so the reader takes a consistent snapshot: it opens every listed segment,
// then lists again and checks each name still refers to the file it opened.
// Open handles keep their content across renames, so a verified set of handles
// is a point-in-time view with no skipped or duplicated segment. If a rotation
// raced the snapshot it retries, up to snapshotAttempts times.
func ReadInstanceTail(dir string, max int) ([]string, error) {
	for attempt := 0; attempt < snapshotAttempts; attempt++ {
		files, ok, err := openSnapshot(dir)
		if err != nil {
			return nil, err
		}
		if !ok {
			continue // rotated while snapshotting; try again
		}
		lines, err := readFiles(files, max)
		for _, f := range files {
			f.Close()
		}
		return lines, err
	}
	return nil, ErrUnstableSegments
}

// openSnapshot opens the listed segments and confirms the listing did not
// change while they were opened. ok=false means a rotation raced the snapshot;
// any opened files are closed in that case.
func openSnapshot(dir string) ([]*os.File, bool, error) {
	paths, err := InstanceSegments(dir)
	if err != nil {
		return nil, false, err
	}
	if len(paths) == 0 {
		return nil, false, fmt.Errorf("no retained console logs in %s", dir)
	}
	if beforeOpenHook != nil {
		beforeOpenHook()
	}
	files := make([]*os.File, 0, len(paths))
	closeAll := func() {
		for _, f := range files {
			f.Close()
		}
	}
	for _, p := range paths {
		f, err := os.Open(p)
		if err != nil {
			closeAll()
			if os.IsNotExist(err) {
				return nil, false, nil // renamed away mid-snapshot
			}
			return nil, false, err
		}
		files = append(files, f)
	}

	again, err := InstanceSegments(dir)
	if err != nil {
		closeAll()
		return nil, false, err
	}
	if len(again) != len(paths) {
		closeAll()
		return nil, false, nil
	}
	for i, p := range again {
		if p != paths[i] {
			closeAll()
			return nil, false, nil
		}
		onDisk, err := os.Stat(p)
		if err != nil {
			closeAll()
			if os.IsNotExist(err) {
				return nil, false, nil
			}
			return nil, false, err
		}
		opened, err := files[i].Stat()
		if err != nil {
			closeAll()
			return nil, false, err
		}
		if !os.SameFile(onDisk, opened) {
			closeAll()
			return nil, false, nil
		}
	}
	return files, true, nil
}

func readFiles(files []*os.File, max int) ([]string, error) {
	var all []string
	for _, f := range files {
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 0, 64*1024), scanBuf)
		for sc.Scan() {
			all = append(all, sc.Text())
		}
		if err := sc.Err(); err != nil {
			return nil, err
		}
	}
	return tail(all, max), nil
}

func readLines(paths []string, max int) ([]string, error) {
	var all []string
	for _, path := range paths {
		b, err := os.ReadFile(path)
		if err != nil {
			if os.IsNotExist(err) {
				continue
			}
			return nil, err
		}
		sc := bufio.NewScanner(bytes.NewReader(b))
		sc.Buffer(make([]byte, 0, 64*1024), scanBuf)
		for sc.Scan() {
			all = append(all, sc.Text())
		}
		if err := sc.Err(); err != nil {
			return nil, err
		}
	}
	return tail(all, max), nil
}

func tail(all []string, max int) []string {
	if max > 0 && len(all) > max {
		return all[len(all)-max:]
	}
	return all
}

// InstanceLog is an instance's combined stdout/stderr log. Each line is written
// as "<RFC3339ms> <stream>: <text>" so the two streams interleave in order and
// `kt logs` can show them together.
type InstanceLog struct {
	rf      *RotatingFile
	now     func() time.Time
	maxLine int
}

// contMarker is appended to a record that was cut short because the line
// exceeded MaxLineBytes; the next record continues it.
const contMarker = " …(cont)"

// OpenInstance opens the combined log for an instance under dir.
func OpenInstance(dir string, opts Options) (*InstanceLog, error) {
	opts = opts.withDefaults()
	rf, err := Open(dir, "console", opts)
	if err != nil {
		return nil, err
	}
	return &InstanceLog{rf: rf, now: time.Now, maxLine: opts.MaxLineBytes}, nil
}

// Stdout and Stderr return line-splitting writers tagged with their stream.
func (l *InstanceLog) Stdout() *StreamWriter { return &StreamWriter{log: l, stream: "stdout"} }
func (l *InstanceLog) Stderr() *StreamWriter { return &StreamWriter{log: l, stream: "stderr"} }

func (l *InstanceLog) appendLine(stream, text string, continued bool) error {
	ts := l.now().UTC().Format("2006-01-02T15:04:05.000Z")
	line := ts + " " + stream + ": " + text
	if continued {
		line += contMarker
	}
	_, err := l.rf.Write([]byte(line + "\n"))
	return err
}

// EventStream tags records about the instance written by Kontiner itself
// (started, ready, exited, stopping), next to its stdout and stderr.
const EventStream = "event"

// Event records something that happened to the instance.
func (l *InstanceLog) Event(text string) error {
	return l.appendLine(EventStream, strings.ReplaceAll(text, "\n", " "), false)
}

// Tail returns the last max combined log records, oldest first.
func (l *InstanceLog) Tail(max int) ([]string, error) { return l.rf.Lines(max) }

// Close flushes and closes the log.
func (l *InstanceLog) Close() error { return l.rf.Close() }

// StreamWriter splits incoming bytes into lines and records each with its stream
// tag. A trailing partial line is buffered until the next newline or Flush.
type StreamWriter struct {
	log     *InstanceLog
	stream  string
	mu      sync.Mutex
	partial []byte
}

// Write records complete lines in p and buffers any trailing partial line. A
// line longer than MaxLineBytes is split into bounded records (each but the
// last marked continued), so neither the partial buffer nor a single record can
// grow without bound.
func (w *StreamWriter) Write(p []byte) (int, error) {
	w.mu.Lock()
	defer w.mu.Unlock()
	w.partial = append(w.partial, p...)
	max := w.log.maxLine
	for {
		i := bytes.IndexByte(w.partial, '\n')
		switch {
		case i >= 0 && i <= max:
			line := string(w.partial[:i])
			w.partial = w.partial[i+1:]
			if err := w.log.appendLine(w.stream, line, false); err != nil {
				return 0, err
			}
		case len(w.partial) > max:
			// No usable newline within the limit: emit a bounded chunk and
			// continue; the next record carries the rest.
			chunk := string(w.partial[:max])
			w.partial = w.partial[max:]
			if err := w.log.appendLine(w.stream, chunk, true); err != nil {
				return 0, err
			}
		default:
			return len(p), nil
		}
	}
}

// Flush records any buffered partial line (e.g. output without a trailing
// newline when the instance exits). It is called after both streams have been
// fully read.
func (w *StreamWriter) Flush() error {
	w.mu.Lock()
	defer w.mu.Unlock()
	if len(w.partial) == 0 {
		return nil
	}
	line := string(w.partial)
	w.partial = nil
	return w.log.appendLine(w.stream, line, false)
}
