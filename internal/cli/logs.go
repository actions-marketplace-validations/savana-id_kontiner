package cli

import (
	"context"
	"errors"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/client"
	"github.com/savana-id/kontiner/internal/logbuf"
	"github.com/savana-id/kontiner/internal/logship"
)

func runLogReplay(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kt worker ship-logs", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dir := fs.String("log-dir", "", "instance directory containing console.log and rotated segments")
	endpoint := fs.String("loki-url", "", "Loki base URL")
	follow := fs.Bool("follow", false, "wait for new logs and retry failed pushes")
	var labels logship.Labels
	fs.StringVar(&labels.Workload, "workload", "", "workload name")
	fs.StringVar(&labels.Worker, "worker", "", "worker name")
	fs.StringVar(&labels.Instance, "instance", "", "instance ID")
	fs.StringVar(&labels.Box, "box", "", "box name")
	fs.StringVar(&labels.Revision, "revision", "", "workload revision")
	fs.StringVar(&labels.Operation, "operation", "", "operation ID")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	u, err := url.Parse(*endpoint)
	if *dir == "" || fs.NArg() != 0 || err != nil || u.Hostname() == "" ||
		(u.Scheme != "http" && u.Scheme != "https") || u.User != nil || u.RawQuery != "" || u.Fragment != "" {
		fmt.Fprintln(stderr, "Supply --log-dir and an HTTP(S) --loki-url without credentials, query, or fragment.")
		return 2
	}
	if err := labels.Validate(); err != nil {
		fmt.Fprintln(stderr, err)
		return 2
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	client := &http.Client{Timeout: 10 * time.Second}
	replay := logship.Replay{Dir: *dir, Labels: labels, Pusher: logship.HTTPPusher{Endpoint: *endpoint, Client: client}}
	var shipped int
	delay := time.Second
	gapReported := false
	for ctx.Err() == nil {
		count, gap, err := replay.Batch(ctx)
		if gap && !gapReported {
			fmt.Fprintln(stderr, "Loki replay gap: the checkpointed log record is no longer retained.")
		}
		gapReported = gap
		if ctx.Err() != nil {
			break
		}
		if err == nil {
			shipped += count
			delay = time.Second
			if count != 0 {
				continue
			}
			if !*follow {
				break
			}
		} else {
			fmt.Fprintln(stderr, err)
			if !*follow {
				return 1
			}
		}
		select {
		case <-ctx.Done():
		case <-time.After(delay):
		}
		if err != nil {
			delay = min(2*delay, 30*time.Second)
		}
	}
	fmt.Fprintf(stdout, "Shipped %d log records.\n", shipped)
	return 0
}

const logsUsage = `Usage: kt logs NAME                  recent logs of Box NAME (or, if no Box has that
                                     name, of the instance or Workload NAME)
       kt logs workload|wk NAME      every instance of a Workload
       kt logs instance|ins ID       one instance (kt get instances lists IDs)
       kt logs --local-dir DIR       on a worker: read one instance's log files directly

Logs come from the workers through the master; no Loki is needed. With
--loki-url (or KONTINER_LOKI_URL) they come from Loki instead, including
instances that are gone. Lines of a Box or Workload start with [INSTANCE].
With -f (--follow), kt keeps printing new lines until Ctrl-C, including
those of instances that start later.
`

// logTarget reads kt logs' positional arguments: NAME (a Box), or a kind
// (box|bx, workload|wk|wl, instance|ins|inst) followed by its name. bare
// reports a NAME given without a kind, which may also name an instance or
// a Workload.
func logTarget(args []string) (kind, name string, bare bool, rest []string) {
	pos := func(i int) bool { return len(args) > i && args[i] != "" && args[i][0] != '-' }
	if !pos(0) {
		return "", "", false, args
	}
	if pos(1) {
		switch args[0] {
		case "box", "boxes", "bx":
			return "box", args[1], false, args[2:]
		case "workload", "workloads", "wk", "wl":
			return "workload", args[1], false, args[2:]
		case "instance", "instances", "ins", "inst":
			return "instance", args[1], false, args[2:]
		}
	}
	return "box", args[0], true, args[1:]
}

func runLogs(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kt logs", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprint(stderr, logsUsage)
		fmt.Fprintln(stderr)
		fs.PrintDefaults()
	}
	endpoint := fs.String("loki-url", os.Getenv("KONTINER_LOKI_URL"), "read history from Loki at this base URL (or KONTINER_LOKI_URL)")
	since := fs.Duration("since", 0, "only lines newer than this, such as 10m (default: no limit; 1h with Loki)")
	limit := fs.Int("limit", 100, "maximum lines per instance, newest kept (1–1000)")
	local := fs.String("local-dir", "", "on a worker, read one instance's retained logs directly from this directory")
	var follow bool
	fs.BoolVar(&follow, "follow", false, "keep printing new lines as they are written, until interrupted (Ctrl-C)")
	fs.BoolVar(&follow, "f", false, "short for --follow")
	o := connFlags(fs)
	kind, name, bare, rest := logTarget(args)
	if err := fs.Parse(rest); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 || *since < 0 || *limit < 1 || *limit > 1000 || (*local == "") == (name == "") {
		fs.Usage()
		return 2
	}

	if follow && (*local != "" || *endpoint != "") {
		fmt.Fprintln(stderr, "kt logs: --follow reads through the master; it cannot be combined with --local-dir or --loki-url")
		return 2
	}
	switch {
	case *local != "":
		return localLogs(*local, *since, *limit, stdout, stderr)
	case *endpoint != "":
		return lokiLogs(*endpoint, kind, name, *since, *limit, stdout, stderr)
	}
	c, code := connect(o, stderr)
	if c == nil {
		return code
	}
	q := url.Values{kind: {name}, "limit": {strconv.Itoa(*limit)}}
	if *since > 0 {
		q.Set("since", since.String())
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	var resp api.LogsResponse
	err := c.JSON(ctx, "GET", "/api/v1/logs?"+q.Encode(), nil, &resp)
	if bare && isNotFound(err) {
		// No Box by that name: kt logs ID (as kt get instances shows it) or
		// kt logs WORKLOAD is what was meant.
		for _, k := range []string{"instance", "workload"} {
			q2 := url.Values{k: {name}, "limit": q["limit"]}
			if *since > 0 {
				q2.Set("since", since.String())
			}
			var r2 api.LogsResponse
			if e2 := c.JSON(ctx, "GET", "/api/v1/logs?"+q2.Encode(), nil, &r2); !isNotFound(e2) {
				kind, resp, err = k, r2, e2
				break
			}
		}
	}
	if err != nil {
		return apiExit(err, stderr)
	}
	f := &logFollower{kind: kind, stdout: stdout, stderr: stderr, seen: map[string]string{}, reported: map[string]bool{}}
	f.print(resp)
	if resp.Truncated {
		fmt.Fprintln(stderr, "kt logs: some older lines were left out to keep the answer small; use a smaller --limit or kt logs instance ID")
	}
	if !follow {
		if len(resp.Errors) > 0 {
			return 1
		}
		return 0
	}
	return f.follow(ctx, func(ctx context.Context, since time.Duration) (api.LogsResponse, error) {
		q := url.Values{kind: {name}, "limit": {"1000"}, "since": {since.String()}}
		var resp api.LogsResponse
		err := c.JSON(ctx, "GET", "/api/v1/logs?"+q.Encode(), nil, &resp)
		return resp, err
	})
}

// isNotFound reports a 404 from the master.
func isNotFound(err error) bool {
	var ae *client.APIError
	return errors.As(err, &ae) && ae.Status == http.StatusNotFound
}

// stamp is a log line's leading timestamp ("<RFC3339ms> <stream>: <text>").
func stamp(line string) string {
	ts, _, _ := strings.Cut(line, " ")
	return ts
}

// followPoll is how often kt logs --follow asks for new lines; tests
// shorten it.
var followPoll = time.Second

// followOverlap is how far before the newest line printed each poll asks
// again, so a line a worker records a little late (or a clock a little
// apart) is not missed; lines already printed are recognised and skipped.
const followOverlap = 10 * time.Second

// logFollower prints log lines once: each poll returns lines already
// printed, recognised by instance, timestamp, and text.
type logFollower struct {
	kind           string
	stdout, stderr io.Writer
	newest         string            // timestamp of the newest line printed
	floor          string            // lines up to this are not printed again (the first answer covered them)
	seen           map[string]string // instance+line -> its timestamp, for lines near newest
	reported       map[string]bool   // errors already shown, so a poll loop does not repeat them
}

// print shows the lines of resp not printed before, and errors not shown
// before.
func (f *logFollower) print(resp api.LogsResponse) {
	for _, it := range resp.Items {
		key := it.Instance + "\x00" + it.Line
		if _, dup := f.seen[key]; dup {
			continue
		}
		ts := stamp(it.Line)
		if f.floor != "" && ts <= f.floor {
			continue // shown already, or left out by --limit
		}
		f.seen[key] = ts
		if ts > f.newest {
			f.newest = ts
		}
		if f.kind == "instance" {
			fmt.Fprintln(f.stdout, it.Line)
		} else {
			fmt.Fprintf(f.stdout, "[%s] %s\n", it.Instance, it.Line)
		}
	}
	for _, e := range resp.Errors {
		msg := fmt.Sprintf("kt logs: %s on %s: %s", e.Instance, e.Node, e.Message)
		if !f.reported[msg] {
			f.reported[msg] = true
			fmt.Fprintln(f.stderr, msg)
		}
	}
	// Forget lines too old for any later poll to return again.
	if t, err := time.Parse(time.RFC3339Nano, f.newest); err == nil {
		cut := t.Add(-2 * followOverlap).UTC().Format("2006-01-02T15:04:05.000Z")
		for k, ts := range f.seen {
			if ts < cut {
				delete(f.seen, k)
			}
		}
	}
}

// follow polls until ctx ends (Ctrl-C), printing new lines. Instances
// that start later (a rollout, a restart) are included: each poll asks for
// the Box, Workload, or instance by name.
func (f *logFollower) follow(ctx context.Context, fetch func(context.Context, time.Duration) (api.LogsResponse, error)) int {
	t := time.NewTicker(followPoll)
	defer t.Stop()
	f.floor = f.newest // only what comes after the lines already shown
	failing := false
	for {
		select {
		case <-ctx.Done():
			return 0
		case <-t.C:
		}
		since := followOverlap
		if last, err := time.Parse(time.RFC3339Nano, f.newest); err == nil {
			since += max(time.Since(last), 0) // a worker clock ahead never shrinks the overlap
		}
		since = min(since.Round(time.Second)+time.Second, 720*time.Hour)
		resp, err := fetch(ctx, since)
		if ctx.Err() != nil {
			return 0
		}
		if err != nil {
			// Keep following through a master restart or a network blip.
			if !failing {
				fmt.Fprintf(f.stderr, "kt logs: %v (retrying)\n", err)
			}
			failing = true
			continue
		}
		failing = false
		f.print(resp)
	}
}

func localLogs(dir string, since time.Duration, limit int, stdout, stderr io.Writer) int {
	lines, err := logbuf.ReadInstanceTail(dir, limit)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	var start time.Time
	if since > 0 {
		start = time.Now().Add(-since)
	}
	for _, line := range lines {
		stamp, _, _ := strings.Cut(line, " ")
		ts, err := time.Parse(time.RFC3339Nano, stamp)
		if err != nil {
			fmt.Fprintln(stderr, "invalid timestamp in local log")
			return 1
		}
		if !ts.Before(start) {
			fmt.Fprintln(stdout, line)
		}
	}
	return 0
}

func lokiLogs(endpoint, kind, name string, since time.Duration, limit int, stdout, stderr io.Writer) int {
	if since == 0 {
		since = time.Hour
	}
	q := logship.History{End: time.Now(), Limit: limit}
	q.Start = q.End.Add(-since)
	switch kind {
	case "box":
		q.Box = name
	case "workload":
		q.Workload = name
	case "instance":
		q.Instance = name
	}
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	entries, err := logship.QueryHistory(ctx, &http.Client{Timeout: 10 * time.Second}, endpoint, q)
	if err != nil {
		fmt.Fprintf(stderr, "%v\nWithout --loki-url, kt logs reads recent logs from the workers; on a worker, kt logs --local-dir DIR reads one instance's files.\n", err)
		return 1
	}
	for _, entry := range entries {
		fmt.Fprintln(stdout, entry.Line)
	}
	return 0
}
