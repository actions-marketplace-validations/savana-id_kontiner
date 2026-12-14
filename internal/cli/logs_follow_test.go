package cli

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/api"
)

func TestLogFollower(t *testing.T) {
	old := followPoll
	followPoll = time.Millisecond
	defer func() { followPoll = old }()

	now := time.Now().UTC()
	at := func(d time.Duration, text string) string {
		return now.Add(d).Format("2006-01-02T15:04:05.000Z") + " stdout: " + text
	}
	line := func(ins, l string) api.LogLine { return api.LogLine{Instance: ins, Line: l} }
	first := api.LogsResponse{Items: []api.LogLine{line("a", at(0, "one"))}} // --limit 1 kept only this
	// Each poll returns the overlap again plus what is new; a new instance
	// (b) appears; one poll fails; an error is repeated by the master.
	polls := []api.LogsResponse{
		{Items: []api.LogLine{line("a", at(-time.Second, "zero: left out by --limit")), line("a", at(0, "one-b: same ms, left out")), line("a", at(0, "one")), line("a", at(time.Second, "two"))}},
		{}, // replaced by a failure below
		{Items: []api.LogLine{line("a", at(time.Second, "two")), line("b", at(time.Second, "two")), line("a", at(2*time.Second, "three"))},
			Errors: []api.LogError{{Instance: "c", Node: "w2", Message: "down"}}},
		{Items: []api.LogLine{line("a", at(2*time.Second, "three"))}, Errors: []api.LogError{{Instance: "c", Node: "w2", Message: "down"}}},
	}
	var out, errOut bytes.Buffer
	f := &logFollower{kind: "box", stdout: &out, stderr: &errOut, seen: map[string]string{}, reported: map[string]bool{}}
	f.print(first)
	ctx, cancel := context.WithCancel(context.Background())
	n := 0
	var sinces []time.Duration
	code := f.follow(ctx, func(_ context.Context, since time.Duration) (api.LogsResponse, error) {
		sinces = append(sinces, since)
		n++
		if n == len(polls) {
			cancel()
		}
		if n == 2 {
			return api.LogsResponse{}, errors.New("connection refused")
		}
		return polls[n-1], nil
	})
	if code != 0 {
		t.Errorf("exit %d after Ctrl-C", code)
	}
	want := "[a] " + at(0, "one") + "\n[a] " + at(time.Second, "two") + "\n[b] " + at(time.Second, "two") + "\n[a] " + at(2*time.Second, "three") + "\n"
	if out.String() != want {
		t.Errorf("printed:\n%s\nwant:\n%s", out.String(), want)
	}
	if got := errOut.String(); strings.Count(got, "connection refused (retrying)") != 1 || strings.Count(got, "c on w2: down") != 1 {
		t.Errorf("stderr: %q", got)
	}
	for _, s := range sinces {
		if s < followOverlap || s > followOverlap+5*time.Second {
			t.Errorf("since %s: want the overlap past the newest line", s)
		}
	}
}

func TestLogsFollowFlags(t *testing.T) {
	if code, _, stderr := run("logs", "--local-dir", t.TempDir(), "-f"); code != 2 || !strings.Contains(stderr, "--follow reads through the master") {
		t.Errorf("-f with --local-dir: %d %q", code, stderr)
	}
	if code, _, stderr := run("logs", "redis", "--follow", "--loki-url", "http://127.0.0.1:1"); code != 2 || !strings.Contains(stderr, "--follow reads through the master") {
		t.Errorf("--follow with Loki: %d %q", code, stderr)
	}
}
