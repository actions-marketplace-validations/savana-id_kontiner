package logbuf

import (
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestRotationBoundsSizeAndRetention(t *testing.T) {
	dir := t.TempDir()
	// Tiny segments, keep 3 files total.
	rf, err := Open(dir, "console", Options{MaxSegmentBytes: 16, MaxSegments: 3})
	if err != nil {
		t.Fatal(err)
	}
	defer rf.Close()

	for i := 0; i < 20; i++ {
		if _, err := rf.Write([]byte(fmt.Sprintf("line-%02d\n", i))); err != nil {
			t.Fatal(err)
		}
	}

	// Retention: at most MaxSegments files exist on disk.
	entries, _ := os.ReadDir(dir)
	logFiles := 0
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), "console.log") {
			logFiles++
		}
	}
	if logFiles > 3 {
		t.Errorf("retained %d segments, want <= 3", logFiles)
	}

	// Only recent lines survive; the newest line is always present.
	lines, err := rf.Lines(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) == 0 || lines[len(lines)-1] != "line-19" {
		t.Errorf("last line = %q, want line-19", lines[len(lines)-1])
	}
	if len(lines) >= 20 {
		t.Errorf("expected old lines to be dropped by rotation, got %d", len(lines))
	}
}

func TestInstanceLogInterleavesStreams(t *testing.T) {
	dir := t.TempDir()
	l, err := OpenInstance(dir, Options{MaxSegmentBytes: 1 << 20, MaxSegments: 3})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()
	// Deterministic timestamps.
	tick := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	l.now = func() time.Time { tick = tick.Add(time.Millisecond); return tick }

	out, errw := l.Stdout(), l.Stderr()
	out.Write([]byte("hello\nwor"))
	errw.Write([]byte("oops\n"))
	out.Write([]byte("ld\n"))

	lines, err := l.Tail(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) != 3 {
		t.Fatalf("got %d lines: %v", len(lines), lines)
	}
	if !strings.Contains(lines[0], "stdout: hello") {
		t.Errorf("line0 = %q", lines[0])
	}
	if !strings.Contains(lines[1], "stderr: oops") {
		t.Errorf("line1 = %q", lines[1])
	}
	if !strings.Contains(lines[2], "stdout: world") {
		t.Errorf("line2 = %q", lines[2])
	}
}

func TestStreamWriterFlushPartial(t *testing.T) {
	dir := t.TempDir()
	l, err := OpenInstance(dir, Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	w := l.Stdout()
	w.Write([]byte("no newline yet"))
	if lines, _ := l.Tail(0); len(lines) != 0 {
		t.Errorf("partial line should not be recorded yet: %v", lines)
	}
	if err := w.Flush(); err != nil {
		t.Fatal(err)
	}
	lines, _ := l.Tail(0)
	if len(lines) != 1 || !strings.Contains(lines[0], "no newline yet") {
		t.Errorf("after flush: %v", lines)
	}
}

func TestTailMax(t *testing.T) {
	dir := t.TempDir()
	rf, err := Open(dir, "console", Options{MaxSegmentBytes: 1 << 20, MaxSegments: 3})
	if err != nil {
		t.Fatal(err)
	}
	defer rf.Close()
	for i := 0; i < 10; i++ {
		rf.Write([]byte(fmt.Sprintf("l%d\n", i)))
	}
	lines, _ := rf.Lines(3)
	if len(lines) != 3 || lines[0] != "l7" || lines[2] != "l9" {
		t.Errorf("tail = %v, want l7..l9", lines)
	}
}

func TestSingleSegmentTruncatesOnRotate(t *testing.T) {
	dir := t.TempDir()
	rf, err := Open(dir, "console", Options{MaxSegmentBytes: 8, MaxSegments: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer rf.Close()
	for i := 0; i < 50; i++ {
		rf.Write([]byte(fmt.Sprintf("line-%02d\n", i)))
	}
	// Only one segment file, and it stays bounded (does not grow with every
	// write the way an append-only reopen would).
	fi, err := os.Stat(filepath.Join(dir, "console.log"))
	if err != nil {
		t.Fatal(err)
	}
	if fi.Size() > 64 {
		t.Errorf("single segment grew to %d bytes, want bounded", fi.Size())
	}
	lines, _ := rf.Lines(0)
	if len(lines) == 0 || lines[len(lines)-1] != "line-49" {
		t.Errorf("newest line missing: %v", lines)
	}
}

func TestLongLineIsSplitAndBounded(t *testing.T) {
	dir := t.TempDir()
	l, err := OpenInstance(dir, Options{MaxLineBytes: 10, MaxSegmentBytes: 1 << 20, MaxSegments: 3})
	if err != nil {
		t.Fatal(err)
	}
	defer l.Close()

	// 95 bytes with no newline: must not grow the partial buffer unbounded, and
	// must be split into multiple bounded, marked records.
	l.Stdout().Write([]byte(strings.Repeat("x", 95)))
	lines, err := l.Tail(0)
	if err != nil {
		t.Fatal(err)
	}
	if len(lines) < 9 {
		t.Fatalf("long line should split into many records, got %d", len(lines))
	}
	for i, ln := range lines {
		if i < len(lines)-1 && !strings.Contains(ln, "(cont)") {
			t.Errorf("non-final chunk %d missing continuation marker: %q", i, ln)
		}
	}
}

func TestEnforceQuotaRemovesInactiveOldestFirst(t *testing.T) {
	base := t.TempDir()
	mk := func(name string, bytes int, age time.Duration) {
		d := filepath.Join(base, name)
		if err := os.MkdirAll(d, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(d, "console.log"), make([]byte, bytes), 0o600); err != nil {
			t.Fatal(err)
		}
		mt := time.Now().Add(-age)
		if err := os.Chtimes(filepath.Join(d, "console.log"), mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	mk("old-inactive", 100, 3*time.Hour)
	mk("new-inactive", 100, 1*time.Hour)
	mk("active", 100, 2*time.Hour)

	active := map[string]bool{"active": true}
	// Quota 250 of 300 total: must drop one inactive (the oldest) to fit.
	if err := EnforceQuota(base, active, 250); err != nil {
		t.Fatal(err)
	}
	if _, err := os.Stat(filepath.Join(base, "old-inactive")); !os.IsNotExist(err) {
		t.Error("oldest inactive should have been removed")
	}
	for _, keep := range []string{"new-inactive", "active"} {
		if _, err := os.Stat(filepath.Join(base, keep)); err != nil {
			t.Errorf("%s should be kept: %v", keep, err)
		}
	}
}

func TestEnforceQuotaActiveExceeds(t *testing.T) {
	base := t.TempDir()
	d := filepath.Join(base, "active")
	os.MkdirAll(d, 0o700)
	os.WriteFile(filepath.Join(d, "console.log"), make([]byte, 500), 0o600)
	if err := EnforceQuota(base, map[string]bool{"active": true}, 100); err != ErrQuotaExceeded {
		t.Errorf("err = %v, want ErrQuotaExceeded", err)
	}
	if _, err := os.Stat(d); err != nil {
		t.Error("active logs must not be deleted even over quota")
	}
}

func TestReopenKeepsHistory(t *testing.T) {
	dir := t.TempDir()
	rf, _ := Open(dir, "console", Options{})
	rf.Write([]byte("before\n"))
	rf.Close()

	// Reopen (as after an agent restart): existing content is still readable.
	rf2, err := Open(dir, "console", Options{})
	if err != nil {
		t.Fatal(err)
	}
	defer rf2.Close()
	rf2.Write([]byte("after\n"))
	lines, _ := rf2.Lines(0)
	if len(lines) != 2 || lines[0] != "before" || lines[1] != "after" {
		t.Errorf("lines = %v, want [before after]", lines)
	}
	_ = filepath.Join(dir, "console.log")
}

// TestReadInstanceTailSurvivesRotationMidRead injects a rotation after the
// reader has listed the segments but before it opens them. Reading by path at
// that point would read shifted files and lose the oldest segment; the
// snapshot reader must detect the change, retry, and return every line exactly
// once, in order.
func TestReadInstanceTailSurvivesRotationMidRead(t *testing.T) {
	dir := t.TempDir()
	// Large MaxSegments so nothing is dropped: every written line must survive.
	rf, err := Open(dir, "console", Options{MaxSegmentBytes: 24, MaxSegments: 50})
	if err != nil {
		t.Fatal(err)
	}
	defer rf.Close()

	n := 0
	write := func(count int) {
		for i := 0; i < count; i++ {
			if _, err := rf.Write([]byte(fmt.Sprintf("line-%03d\n", n))); err != nil {
				t.Fatal(err)
			}
			n++
		}
	}
	write(12) // several segments

	fired := 0
	beforeOpenHook = func() {
		if fired == 0 {
			write(3) // forces at least one rotation at the racy moment
		}
		fired++
	}
	defer func() { beforeOpenHook = nil }()

	lines, err := ReadInstanceTail(dir, 0)
	if err != nil {
		t.Fatal(err)
	}
	if fired < 2 {
		t.Errorf("expected a retry after the injected rotation, hook fired %d time(s)", fired)
	}
	if len(lines) != n {
		t.Fatalf("got %d lines, want %d (no loss, no duplication): %v", len(lines), n, lines)
	}
	for i, ln := range lines {
		if want := fmt.Sprintf("line-%03d", i); ln != want {
			t.Fatalf("line %d = %q, want %q", i, ln, want)
		}
	}
}

func TestReadInstanceTailGivesUpWhenAlwaysRotating(t *testing.T) {
	dir := t.TempDir()
	rf, err := Open(dir, "console", Options{MaxSegmentBytes: 24, MaxSegments: 50})
	if err != nil {
		t.Fatal(err)
	}
	defer rf.Close()
	for i := 0; i < 6; i++ {
		rf.Write([]byte(fmt.Sprintf("line-%03d\n", i)))
	}
	k := 100
	beforeOpenHook = func() {
		for j := 0; j < 3; j++ { // rotate on every attempt
			rf.Write([]byte(fmt.Sprintf("line-%03d\n", k)))
			k++
		}
	}
	defer func() { beforeOpenHook = nil }()

	if _, err := ReadInstanceTail(dir, 0); err != ErrUnstableSegments {
		t.Errorf("err = %v, want ErrUnstableSegments", err)
	}
}
