package cli

import (
	"context"
	"flag"
	"fmt"
	"io"
	"net/url"
	"strings"
	"time"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/master"
)

const nodeOpsUsage = `Usage:
  kt node cordon NAME          No new placements on the node
  kt node uncordon NAME        Schedulable again (clears cordon and drain)
  kt node drain NAME [--wait]  Cordon and move stateless instances elsewhere
  kt node fence NAME           Isolate a node suspected to have failed
  kt node unfence NAME --method stop|power|storage (--all | --instances ID,... --volumes NAME,...)
                               Clear the fence with stop evidence (the node stays cordoned)`

// runNodeOp runs the operator node commands; ok is false for another
// subcommand.
func runNodeOp(args []string, stdout, stderr io.Writer) (code int, ok bool) {
	if len(args) == 0 {
		return 0, false
	}
	switch args[0] {
	case "cordon", "uncordon", "drain", "fence", "unfence":
	default:
		return 0, false
	}
	if len(args) < 2 || strings.HasPrefix(args[1], "-") {
		fmt.Fprintln(stderr, nodeOpsUsage)
		return 2, true
	}
	verb, name := args[0], args[1]
	fs := flag.NewFlagSet("kt node "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	output := fs.String("output", "text", "text or json")
	wait := fs.Bool("wait", false, "drain: wait until only blocked instances are left")
	timeout := fs.Duration("timeout", 15*time.Minute, "drain --wait: stop waiting after this long")
	method := fs.String("method", "", "unfence: how the stop was established: stop, power, or storage")
	all := fs.Bool("all", false, "unfence: the evidence covers every instance and volume recorded at fencing")
	instances := fs.String("instances", "", "unfence: comma-separated instances proven stopped")
	volumes := fs.String("volumes", "", "unfence: comma-separated volumes proven unmounted")
	o := connFlags(fs)
	if err := fs.Parse(args[2:]); err != nil {
		return 2, true
	}
	if verb == "unfence" && (*method == "" || (!*all && *instances == "" && *volumes == "")) {
		fmt.Fprintln(stderr, "kt node unfence needs --method and the evidence (--all, or --instances/--volumes)")
		return 2, true
	}
	c, code := connect(o, stderr)
	if c == nil {
		return code, true
	}
	ctx := context.Background()
	path := "/api/v1/nodes/" + url.PathEscape(name) + "/" + verb
	switch verb {
	case "drain":
		var st master.DrainStatus
		if err := c.JSON(ctx, "POST", path, nil, &st); err != nil {
			return apiExit(err, stderr), true
		}
		deadline := time.Now().Add(*timeout)
		for *wait && !st.Done {
			if time.Now().After(deadline) {
				printDrain(stdout, st, *output)
				fmt.Fprintf(stderr, "node %s: still draining after %s\n", name, *timeout)
				return 1, true
			}
			time.Sleep(2 * time.Second)
			if err := c.JSON(ctx, "GET", path, nil, &st); err != nil {
				return apiExit(err, stderr), true
			}
		}
		printDrain(stdout, st, *output)
		return 0, true
	case "unfence":
		req := api.UnfenceRequest{Method: *method, All: *all, Instances: splitList(*instances), Volumes: splitList(*volumes)}
		var n cluster.Node
		if err := c.JSON(ctx, "POST", path, req, &n); err != nil {
			return apiExit(err, stderr), true
		}
		printNode(stdout, n, *output, "unfenced (still cordoned: kt node uncordon "+name+" when it is good)")
		return 0, true
	}
	var n cluster.Node
	if err := c.JSON(ctx, "POST", path, nil, &n); err != nil {
		return apiExit(err, stderr), true
	}
	msg := map[string]string{
		"cordon":   "cordoned",
		"uncordon": "schedulable",
		"fence":    "fenced; its stateless instances are being replaced elsewhere",
	}[verb]
	if verb == "fence" && n.FenceInfo != nil {
		msg += fmt.Sprintf(" (epoch %d). To unfence, prove these stopped: instances %v, volumes %v",
			n.FenceInfo.Epoch, n.FenceInfo.Instances, n.FenceInfo.Volumes)
	}
	printNode(stdout, n, *output, msg)
	return 0, true
}

func printNode(w io.Writer, n cluster.Node, output, msg string) {
	if output == "json" {
		printJSON(w, n)
		return
	}
	fmt.Fprintf(w, "node %s: %s\n", n.Name, msg)
}

func printDrain(w io.Writer, st master.DrainStatus, output string) {
	if output == "json" {
		printJSON(w, st)
		return
	}
	state := "draining"
	if st.Done {
		state = "drained"
	}
	fmt.Fprintf(w, "node %s: %s\n", st.Node, state)
	for _, r := range st.Remaining {
		line := fmt.Sprintf("  %s (%s/%s)", r.Instance, r.Box, r.Workload)
		if r.Blocked != "" {
			line += ": " + r.Blocked
		} else {
			line += ": being replaced"
		}
		fmt.Fprintln(w, line)
	}
}

func splitList(s string) []string {
	var out []string
	for _, p := range strings.Split(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// runRestoreHold shows or lifts the hold after a control-plane restore.
func runRestoreHold(args []string, stdout, stderr io.Writer) int {
	if len(args) == 0 || (args[0] != "status" && args[0] != "release") {
		fmt.Fprintln(stderr, "Usage: kt restore status | kt restore release [--force]")
		return 2
	}
	verb := args[0]
	fs := flag.NewFlagSet("kt restore "+verb, flag.ContinueOnError)
	fs.SetOutput(stderr)
	output := fs.String("output", "text", "text or json")
	force := fs.Bool("force", false, "release: lift the hold despite waiting nodes or conflicts")
	o := connFlags(fs)
	if err := fs.Parse(args[1:]); err != nil {
		return 2
	}
	c, code := connect(o, stderr)
	if c == nil {
		return code
	}
	var st master.RestoreHoldStatus
	var err error
	if verb == "status" {
		err = c.JSON(context.Background(), "GET", "/api/v1/restore-hold", nil, &st)
	} else {
		err = c.JSON(context.Background(), "POST", "/api/v1/restore-hold/release", api.ReleaseRequest{Force: *force}, &st)
	}
	if err != nil {
		return apiExit(err, stderr)
	}
	if *output == "json" {
		printJSON(stdout, st)
		return 0
	}
	switch {
	case !st.Active && verb == "status":
		fmt.Fprintln(stdout, "no restore hold")
		return 0
	case !st.Active:
		fmt.Fprintln(stdout, "no restore hold to release")
		return 0
	case verb == "release":
		fmt.Fprintln(stdout, "restore hold released; workloads with volumes may start")
		return 0
	}
	fmt.Fprintf(stdout, "restore hold since %s (control-plane epoch %d): workloads with volumes are not started and no volume copy is deleted\n",
		st.Hold.At.Format(time.RFC3339), st.Hold.Epoch)
	for _, n := range st.Waiting {
		fmt.Fprintf(stdout, "  waiting for %s to resync (if it is gone: kt node fence %s)\n", n, n)
	}
	for _, c := range st.Conflicts {
		fmt.Fprintln(stdout, "  conflict: "+c)
	}
	if st.Clear() {
		fmt.Fprintln(stdout, "  clear: the hold lifts on the next controller pass")
	}
	return 0
}
