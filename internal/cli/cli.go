// Package cli implements the kontiner command-line interface.
package cli

import (
	"context"
	"encoding/json"
	"flag"
	"fmt"
	"github.com/savana-id/kontiner/internal/agent"
	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/version"
	"io"
	"os"
	"os/signal"
	"path/filepath"
	"syscall"
	"time"

	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/preflight"
	"github.com/savana-id/kontiner/internal/standalone"
	"github.com/savana-id/kontiner/internal/worker"
)

const usage = `Kontiner manages Linux container workloads.

Usage:
  kontiner help               Show this help
  kontiner version            Print the Kontiner version
  kontiner logs WORKLOAD      Query historical logs in Loki
  kontiner worker preflight   Check Linux host requirements for a worker
  kontiner worker run         Start the worker agent (standalone: runs Box manifests from <data-dir>/boxes)
  kontiner worker ship-logs   Replay an instance's retained logs to Loki
  kontiner image import PATH  Add an image to the worker's cache from an OCI layout or docker archive
  kontiner registry init      Run the private registry on this worker (also: registry user add|rotate|remove|list)
  kontiner master init        Bootstrap the control plane (CA, token store)
  kontiner master serve       Run the HTTPS API (mTLS)
  kontiner master user create Issue an operator, deployer, or monitoring identity
  kontiner master backup      Write a verified copy of the control-plane state
  kontiner master restore     Restore the state from a backup (master stopped)
  kontiner node token create  Issue a worker enrollment token
  kontiner node join          Enroll this worker with a master (then: kontiner worker run)
  kontiner context add NAME   Save an API server and identity (also: use, remove, list)
  kontiner apply -f FILE      Apply a Box manifest (--dry-run, --wait, --output json)
  kontiner operation wait ID  Follow an operation (also: get, abort)
  kontiner get nodes          List workers
  kontiner get boxes          List Boxes with revision, last operation, and ready instances
  kontiner describe box NAME  Desired, last successful, and actual state
  kontiner rollback box NAME  Re-apply the last successful (or a given) revision
  kontiner delete box NAME    Stop a Box's instances and remove it (volumes are kept)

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
	case "version", "--version":
		fmt.Fprintln(stdout, version.Version)
		return 0
	case "logs":
		return runLogs(args[1:], stdout, stderr)
	case "worker":
		return runWorker(args[1:], stdout, stderr)
	case "apply":
		return runApply(args[1:], stdout, stderr)
	case "operation":
		return runOperation(args[1:], stdout, stderr)
	case "get":
		return runGet(args[1:], stdout, stderr)
	case "rollback":
		return runRollback(args[1:], stdout, stderr)
	case "delete":
		return runDelete(args[1:], stdout, stderr)
	case "describe":
		return runDescribe(args[1:], stdout, stderr)
	case "context":
		return runContext(args[1:], stdout, stderr)
	case "registry":
		return runRegistry(args[1:], stdout, stderr)
	case "image":
		return runImage(args[1:], stdout, stderr)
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
		fmt.Fprintln(stderr, "Usage: kontiner master <init|serve|user create|backup|restore>")
		return 2
	}
	switch args[0] {
	case "init":
		return runMasterInit(args[1:], stdout, stderr)
	case "serve":
		return runMasterServe(args[1:], stdout, stderr)
	case "user":
		return runMasterUser(args[1:], stdout, stderr)
	case "backup":
		return runMasterBackup(args[1:], stdout, stderr)
	case "restore":
		return runMasterRestore(args[1:], stdout, stderr)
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
	defer m.Close()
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
	if len(args) > 0 && args[0] == "join" {
		return runNodeJoin(args[1:], stdout, stderr)
	}
	if len(args) < 2 || args[0] != "token" || args[1] != "create" {
		fmt.Fprintln(stderr, "Usage: kontiner node token create | kontiner node join")
		return 2
	}
	fs := flag.NewFlagSet("kontiner node token create", flag.ContinueOnError)
	fs.SetOutput(stderr)
	dataDir := fs.String("data-dir", "/var/lib/kontiner", "master data directory")
	ttl := fs.Duration("ttl", time.Hour, "token validity")
	if err := fs.Parse(args[2:]); err != nil {
		return 2
	}
	m, err := master.OpenAuthority(*dataDir)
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
	fmt.Fprintf(stdout, "cluster CA: %s\n", ca.Fingerprint(m.CA.Cert))
	fmt.Fprintf(stdout, "join a worker with:\n  kontiner node join --server https://<master>:8443 --token %s --ca-sha256 %s --name <node>\n",
		token, ca.Fingerprint(m.CA.Cert))
	return 0
}

func runWorker(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 {
		fmt.Fprintln(stderr, "Usage: kontiner worker <preflight|run|ship-logs>")
		return 2
	}
	switch args[0] {
	case "preflight":
		return runPreflight(args[1:], stdout, stderr)
	case "run":
		return runAgent(args[1:], stdout, stderr)
	case "ship-logs":
		return runLogReplay(args[1:], stdout, stderr)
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
	standaloneFlag := fs.Bool("standalone", false, "run without a master even if this worker joined one (default: standalone only when not joined)")
	metricsListen := fs.String("metrics-listen", "", "private address for the optional Prometheus /metrics endpoint")
	advertise := fs.String("advertise", "", "address other nodes and the ingress reach this worker on (default: the local IP used to reach the master)")
	interval := fs.Duration("sync-interval", 2*time.Second, "how often to sync with the master")
	allowNonBtrfs := fs.Bool("allow-non-btrfs", false, "lab/dev only: start with the data dir on a non-btrfs filesystem (volumes are plain directories; no snapshots or moves)")
	userNS := fs.Bool("userns", true, "run workloads in a user namespace (container 0-65535 = host 100000-165535)")
	boxesDir := fs.String("boxes", "", "standalone mode: directory of Box manifests to run (default <data-dir>/boxes)")
	if err := fs.Parse(args); err != nil {
		if err == flag.ErrHelp {
			return 0
		}
		return 2
	}
	joined := false
	if info, err := agent.LoadCluster(*dataDir); err == nil {
		joined = true
		if *name == "" {
			*name = info.NodeName
		}
	}
	connected := joined && !*standaloneFlag

	cfg := worker.Config{DataDir: *dataDir, NodeName: *name, Standalone: !connected, MetricsListen: *metricsListen, AllowNonBtrfs: *allowNonBtrfs}
	w, results, err := worker.Bootstrap(preflight.OSProber{}, cfg)
	writePreflightText(stdout, results)
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}

	ctx, stop := signal.NotifyContext(context.Background(), os.Interrupt, syscall.SIGTERM)
	defer stop()
	syncErr := make(chan error, 1)
	node := w.State.NodeName
	if node == "" {
		node = w.State.NodeID
	}
	exs, err := newExecutors(ctx, executorOptions{DataDir: *dataDir, Node: node, UserNS: *userNS, AllowNonBtrfs: *allowNonBtrfs, Log: stdout})
	if err != nil {
		fmt.Fprintln(stderr, err)
		return 1
	}
	ex := exs.Work
	bootErr := make(chan error, 1)
	go func() { bootErr <- runBootstrap(ctx, *dataDir, node, exs, stdout) }()
	if connected {
		moves := &agent.MoveCleanup{Store: exs.Volumes, Snap: exs.Snap}
		go func() { syncErr <- runConnected(ctx, *dataDir, *advertise, *interval, ex, moves, stdout) }()
	} else {
		dir := *boxesDir
		if dir == "" {
			dir = filepath.Join(*dataDir, "boxes")
		}
		c := &standalone.Controller{Dir: dir, Exec: ex, Node: node, Log: stdout}
		go func() { syncErr <- c.Run(ctx) }()
	}
	agentErr := make(chan error, 1)
	go func() { agentErr <- w.Run(ctx, stdout) }()
	select {
	case err = <-syncErr:
		stop()
		<-agentErr
	case err = <-bootErr:
		stop()
		<-agentErr
	case err = <-agentErr:
		stop()
	}
	if err != nil {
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
