// Package cli implements the kontiner command-line interface.
package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"os"
	"os/signal"
	"syscall"
	"time"

	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/preflight"
	"github.com/savana-id/kontiner/internal/worker"
)

const usage = `Kontiner manages Linux container workloads.

Usage:
  kontiner help               Show this help
  kontiner worker preflight   Check Linux host requirements for a worker
  kontiner worker run         Start the worker agent (standalone)
  kontiner master init        Bootstrap the control plane (CA, token store)
  kontiner node token create  Issue a worker enrollment token

Run "kontiner <command> --help" for command options.
`

// Run executes the CLI with the given arguments (excluding the program name)
// and returns a process exit code.
func Run(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprint(stdout, usage)
		return 0
	}
	switch args[0] {
	case "help", "--help", "-h":
		fmt.Fprint(stdout, usage)
		return 0
	case "worker":
		return runWorker(args[1:], stdout, stderr)
	case "master":
		return runMaster(args[1:], stdout, stderr)
	case "node":
		return runNode(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "Unknown command: %q\nRun kontiner help for usage.\n", args[0])
		return 2
	}
}

func runMaster(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "Usage: kontiner master init")
		return 2
	}
	switch args[0] {
	case "init":
		return runMasterInit(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "Unknown master command: %q\nRun kontiner help for usage.\n", args[0])
		return 2
	}
}

func runMasterInit(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kontiner master init", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("data-dir", "/var/lib/kontiner", "master data directory")
	tokenTTL := fs.Duration("token-ttl", time.Hour, "validity of the first enrollment token (max 24h)")
	if err := fs.Parse(args); err != nil {
		return 2
	}
	m, err := master.Bootstrap(*dataDir)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	if m.CACreated {
		fmt.Fprintf(stdout, "created cluster CA at %s/master/pki\n", *dataDir)
	} else {
		fmt.Fprintf(stdout, "reusing existing cluster CA at %s/master/pki\n", *dataDir)
	}
	token, err := m.IssueEnrollmentToken(*tokenTTL)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, "first enrollment token (valid %s): %s\n", *tokenTTL, token)
	return 0
}

func runNode(args []string, stdout, stderr io.Writer) int {
	if len(args) < 2 || args[0] != "token" || args[1] != "create" {
		fmt.Fprintln(stderr, "Usage: kontiner node token create")
		return 2
	}
	fs := flag.NewFlagSet("kontiner node token create", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("data-dir", "/var/lib/kontiner", "master data directory")
	ttl := fs.Duration("ttl", time.Hour, "token validity")
	if err := fs.Parse(args[2:]); err != nil {
		return 2
	}
	m, err := master.Bootstrap(*dataDir)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	token, err := m.IssueEnrollmentToken(*ttl)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	fmt.Fprintf(stdout, "enrollment token (valid %s): %s\n", *ttl, token)
	return 0
}

func runWorker(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "Usage: kontiner worker <preflight|run>")
		return 2
	}
	switch args[0] {
	case "preflight":
		return runPreflight(args[1:], stdout, stderr)
	case "run":
		return runAgent(args[1:], stdout, stderr)
	default:
		fmt.Fprintf(stderr, "Unknown worker command: %q\nRun kontiner help for usage.\n", args[0])
		return 2
	}
}

func runPreflight(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kontiner worker preflight", flag.ContinueOnError)
	fs.SetOutput(stderr)
	asJSON := fs.Bool("json", false, "output results as JSON")
	dataDir := fs.String("data-dir", "/var/lib/kontiner", "worker data directory expected on btrfs")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	results := preflight.Run(preflight.OSProber{}, *dataDir)

	if *asJSON {
		if err := writeJSON(stdout, results); err != nil {
			fmt.Fprintln(stderr, err)
			return 1
		}
	} else {
		writePreflightText(stdout, results)
	}

	if preflight.HasFailures(results) {
		fmt.Fprintln(stderr, "preflight failed: resolve the FAIL items above")
		return 1
	}
	return 0
}

func runAgent(args []string, stdout, stderr io.Writer) int {
	fs := flag.NewFlagSet("kontiner worker run", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("data-dir", "/var/lib/kontiner", "worker data directory expected on btrfs")
	name := fs.String("name", "", "worker node name")
	standalone := fs.Bool("standalone", true, "run without a master")
	if err := fs.Parse(args); err != nil {
		return 2
	}

	cfg := worker.Config{DataDir: *dataDir, NodeName: *name, Standalone: *standalone}
	agent, results, err := worker.Bootstrap(preflight.OSProber{}, cfg)
	writePreflightText(stdout, results)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	if err := agent.Run(ctx, stdout); err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	return 0
}

func writePreflightText(w io.Writer, results []preflight.Result) {
	for _, r := range results {
		fmt.Fprintf(w, "[%s] %s: %s\n", r.Status, r.Name, r.Detail)
		if r.Fix != "" && r.Status != preflight.Pass {
			fmt.Fprintf(w, "        fix: %s\n", r.Fix)
		}
	}
}

func writeJSON(w io.Writer, v any) error {
	enc := json.NewEncoder(w)
	enc.SetIndent("", "  ")
	return enc.Encode(v)
}
