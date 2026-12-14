//go:build linux

package logship

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/savana-id/kontiner/internal/logbuf"
)

func TestReplayResumesAfterLokiOutageAndRotation(t *testing.T) {
	dir := t.TempDir()
	log, err := logbuf.OpenInstance(dir, logbuf.Options{MaxSegmentBytes: 70, MaxSegments: 3})
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	writer := log.Stdout()
	write := func(line string) {
		t.Helper()
		if _, err := fmt.Fprintln(writer, line); err != nil {
			t.Fatal(err)
		}
	}
	write("first")
	var status atomic.Int32
	status.Store(http.StatusNoContent)
	lines := make(chan string, 10)
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		var payload lokiPush
		if err := json.NewDecoder(req.Body).Decode(&payload); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			return
		}
		code := int(status.Load())
		if code == http.StatusNoContent {
			for _, stream := range payload.Streams {
				for _, entry := range stream.Values {
					lines <- entry[1].(string)
				}
			}
		}
		w.WriteHeader(code)
	}))
	defer server.Close()
	replay := Replay{Dir: dir, Labels: Labels{Workload: "notes", Instance: "i1", Worker: "w1"}, Pusher: HTTPPusher{Endpoint: server.URL}}
	check := func(want int, wantErr bool) {
		t.Helper()
		count, gap, err := replay.Batch(context.Background())
		if count != want || gap || (err != nil) != wantErr {
			t.Fatalf("batch = %d, gap %t, %v", count, gap, err)
		}
	}
	check(1, false)
	write("second")
	write("third")
	checkpoint := filepath.Join(dir, "loki-checkpoint.json")
	before, err := os.ReadFile(checkpoint)
	if err != nil {
		t.Fatal(err)
	}
	for _, blocked := range []int{http.StatusServiceUnavailable, 260} {
		status.Store(int32(blocked))
		check(0, true)
	}
	after, err := os.ReadFile(checkpoint)
	if err != nil || string(after) != string(before) {
		t.Fatalf("failed push changed checkpoint: %v", err)
	}
	local, err := log.Tail(0)
	if err != nil || len(local) != 3 {
		t.Fatalf("local logs during outage: %v, %v", local, err)
	}
	status.Store(http.StatusNoContent)
	replay = Replay{Dir: dir, Labels: replay.Labels, Pusher: replay.Pusher}
	check(1, false)
	check(1, false)
	check(0, false)
	if len(lines) != 3 {
		t.Fatalf("accepted %d records, want 3", len(lines))
	}
	for _, want := range []string{"first", "second", "third"} {
		if got := <-lines; !strings.HasSuffix(got, "stdout: "+want) {
			t.Fatalf("shipped %q, want %q", got, want)
		}
	}
}

func TestReplayReportsEvictedCheckpoint(t *testing.T) {
	dir := t.TempDir()
	log, err := logbuf.OpenInstance(dir, logbuf.Options{MaxSegmentBytes: 45, MaxSegments: 1})
	if err != nil {
		t.Fatal(err)
	}
	defer log.Close()
	writer := log.Stderr()
	replay := Replay{Dir: dir, Labels: Labels{Workload: "notes", Instance: "i1", Worker: "w1"}, Pusher: &fakePusher{}}
	for i, line := range []string{"first record", "next record"} {
		if _, err := fmt.Fprintln(writer, line); err != nil {
			t.Fatal(err)
		}
		count, gap, err := replay.Batch(context.Background())
		if err != nil || count != 1 || gap != (i == 1) {
			t.Fatalf("batch %d = %d, gap %t, %v", i, count, gap, err)
		}
	}
}

func TestReplayBoundsBatchAndResumesWithinSegment(t *testing.T) {
	dir := t.TempDir()
	const line = "2026-12-14T02:55:00.000Z stdout: retained\n"
	records := strings.Repeat(line, replayRecords+1)
	if err := os.WriteFile(filepath.Join(dir, "console.log"), []byte(records), 0o600); err != nil {
		t.Fatal(err)
	}
	replay := Replay{Dir: dir, Labels: Labels{Workload: "notes", Instance: "i1", Worker: "w1"}, Pusher: &fakePusher{}}
	for _, want := range []int{replayRecords, 1, 0} {
		count, gap, err := replay.Batch(context.Background())
		if err != nil || gap || count != want {
			t.Fatalf("batch = %d, gap %t, %v; want %d", count, gap, err, want)
		}
	}
}
