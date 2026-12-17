package agent

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"net/netip"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"syscall"
	"time"

	"github.com/savana-id/kontiner/internal/logrelay"
)

// execOutputMax bounds what one exec returns per stream; with base64 the
// reply stays inside the master's 1 MiB request limit.
const execOutputMax = 320 << 10

// execStopGrace is how long a timed-out command has after SIGTERM before
// runc is killed.
const execStopGrace = 5 * time.Second

var instanceIDRE = regexp.MustCompile(`^[a-z0-9][a-z0-9.-]{0,159}$`)

// RuncExec runs kt exec commands in this worker's containers with
// `runc exec`: in the container's namespaces, as its process user and
// working directory, without a terminal or stdin.
type RuncExec struct {
	InstanceIP func(string) (netip.Addr, bool)
	Binary     string   // default "runc"
	Roots      []string // runc state directories to look for the instance in
}

// Exec runs req and reports how it ended. It never returns an error: a
// command that could not run is reported in the result.
func (e RuncExec) Exec(ctx context.Context, req logrelay.ExecRequest) logrelay.ExecResult {
	if !instanceIDRE.MatchString(req.Instance) {
		return logrelay.ExecResult{Error: fmt.Sprintf("invalid instance ID %q", req.Instance)}
	}
	if len(req.Command) == 0 {
		return logrelay.ExecResult{Error: "no command"}
	}
	root := ""
	for _, r := range e.Roots {
		if _, err := os.Stat(filepath.Join(r, req.Instance, "state.json")); err == nil {
			root = r
			break
		}
	}
	if root == "" {
		return logrelay.ExecResult{Error: fmt.Sprintf("instance %s has no running container on this worker", req.Instance)}
	}
	bin := e.Binary
	if bin == "" {
		bin = "runc"
	}
	timeout := time.Duration(req.TimeoutSeconds) * time.Second
	if timeout <= 0 {
		timeout = 30 * time.Second
	}
	cctx, cancel := context.WithTimeout(ctx, timeout)
	defer cancel()

	args := append([]string{"--root", root, "exec", req.Instance}, req.Command...)
	cmd := exec.CommandContext(cctx, bin, args...)
	stdout, stderr := &capped{max: execOutputMax}, &capped{max: execOutputMax}
	cmd.Stdout, cmd.Stderr = stdout, stderr
	// runc forwards SIGTERM to the command; if it does not end, runc is
	// killed after the grace period.
	cmd.Cancel = func() error { return cmd.Process.Signal(syscall.SIGTERM) }
	cmd.WaitDelay = execStopGrace
	err := cmd.Run()

	res := logrelay.ExecResult{Stdout: stdout.Bytes(), Stderr: stderr.Bytes(),
		Truncated: stdout.cut || stderr.cut, TimedOut: errors.Is(cctx.Err(), context.DeadlineExceeded)}
	var ee *exec.ExitError
	switch {
	case err == nil:
	case errors.As(err, &ee):
		res.ExitCode = ee.ExitCode()
		if res.ExitCode < 0 { // ended by a signal
			res.ExitCode = 128 + int(syscall.SIGKILL)
			if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
				res.ExitCode = 128 + int(ws.Signal())
			}
		}
	case res.TimedOut:
		res.ExitCode = 124
	default:
		return logrelay.ExecResult{Error: fmt.Sprintf("exec in %s: %v", req.Instance, err)}
	}
	if res.TimedOut && res.ExitCode == 0 {
		res.ExitCode = 124
	}
	return res
}

// capped keeps the first max bytes written to it and notes what it dropped.
// The buffer is a named field, not embedded: an embedded bytes.Buffer would
// give capped a ReadFrom that io.Copy prefers over Write, bypassing the cap.
type capped struct {
	buf bytes.Buffer
	max int
	cut bool
}

func (c *capped) Write(p []byte) (int, error) {
	if room := c.max - c.buf.Len(); room < len(p) {
		c.cut = true
		if room > 0 {
			c.buf.Write(p[:room])
		}
		return len(p), nil
	}
	return c.buf.Write(p)
}

func (c *capped) Bytes() []byte { return c.buf.Bytes() }
