// Command uptime is a sample Kontiner plugin with both parts a plugin that
// provides kinds can have. It provides the kind UptimeCheck
// (uptime.example.io/v1):
//
//	uptime agent     the per-Box agent: the master runs it as uptime-agent in
//	                 each Box with an UptimeCheck; it probes the checks' URLs
//	                 from inside the Box and reports the result as status.
//	uptime operator  the central operator, in the Box plugin-uptime: it reads
//	                 every check's status and serves a summary page and
//	                 Prometheus metrics on :8080.
package main

import (
	"context"
	"fmt"
	"log/slog"
	"os"
	"os/signal"
	"syscall"

	"github.com/savana-id/kontiner/sdk"
)

// Kind is the kind this plugin provides.
const Kind = "UptimeCheck"

func main() {
	if len(os.Args) != 2 || (os.Args[1] != "agent" && os.Args[1] != "operator") {
		fmt.Fprintln(os.Stderr, "usage: uptime agent|operator")
		os.Exit(2)
	}
	log := slog.New(slog.NewJSONHandler(os.Stderr, nil))
	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	c, err := sdk.InCluster()
	if err != nil {
		log.Error("connect", "err", err)
		os.Exit(1)
	}
	switch os.Args[1] {
	case "agent":
		err = runAgent(ctx, c, os.Getenv("KONTINER_BOX"), log)
	case "operator":
		err = runOperator(ctx, c, ":8080", log)
	}
	if err != nil && ctx.Err() == nil {
		log.Error("stopped", "err", err)
		os.Exit(1)
	}
}
