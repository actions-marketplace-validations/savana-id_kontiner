package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"os/signal"
	"strings"
	"syscall"
	"time"

	"github.com/savana-id/kontiner/internal/logbuf"
	"github.com/savana-id/kontiner/internal/logship"
)

func runLogReplay(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kontiner worker ship-logs", flag.ContinueOnError)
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

func runLogs(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kontiner logs", flag.ContinueOnError)
	fs.SetOutput(stderr)
	fs.Usage = func() {
		fmt.Fprintln(stderr, "Usage: kontiner logs WORKLOAD [--since 1h] [--limit 100] [--instance ID]")
		fmt.Fprintln(stderr, "       kontiner logs --local-dir DIR [--since 1h] [--limit 100]")
		fs.PrintDefaults()
	}
	endpoint := fs.String("loki-url", os.Getenv("KONTINER_LOKI_URL"), "Loki base URL (or KONTINER_LOKI_URL)")
	since := fs.Duration("since", time.Hour, "time window ending now")
	limit := fs.Int("limit", 100, "maximum records to show (1–1000)")
	instance := fs.String("instance", "", "filter by instance ID")
	local := fs.String("local-dir", "", "read one instance's retained logs directly from the worker")
	var workload string
	if len(args) > 0 && len(args[0]) > 0 && args[0][0] != '-' {
		workload, args = args[0], args[1:]
	}
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	if fs.NArg() != 0 || *since <= 0 || *limit < 1 || *limit > 1000 ||
		(*local == "" && (workload == "" || *endpoint == "")) ||
		(*local != "" && (workload != "" || *instance != "")) {
		fs.Usage()
		return 2
	}

	end := time.Now()
	start := end.Add(-*since)
	if *local != "" {
		lines, err := logbuf.ReadInstanceTail(*local, *limit)
		if err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
		for _, line := range lines {
			stamp, _, _ := strings.Cut(line, " ")
			ts, err := time.Parse(time.RFC3339Nano, stamp)
			if err != nil {
				fmt.Fprintln(stderr, "invalid timestamp in local log")
				return 1
			}
			if !ts.Before(start) && ts.Before(end) {
				fmt.Fprintln(stdout, line)
			}
		}
		return 0
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	client := &http.Client{Timeout: 10 * time.Second}
	entries, err := logship.QueryHistory(ctx, client, *endpoint, logship.History{
		Workload: workload, Instance: *instance, Start: start, End: end, Limit: *limit,
	})
	if err != nil {
		fmt.Fprintf(stderr, "%v\nUse kontiner logs --local-dir DIR on the worker to read retained instance logs.\n", err)
		return 1
	}
	for _, entry := range entries {
		fmt.Fprintln(stdout, entry.Line)
	}
	return 0
}
