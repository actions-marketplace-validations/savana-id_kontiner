package runtime

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
)

// WriteBundle writes config.json for spec into an OCI bundle directory,
// creating the directory if needed. The rootfs is referenced by Root.Path and
// need not live inside the bundle.
func WriteBundle(bundleDir string, spec *Spec) error {
	if err := os.MkdirAll(bundleDir, 0o700); err != nil {
		return err
	}
	b, err := json.MarshalIndent(spec, "", "  ")
	if err != nil {
		return err
	}
	return os.WriteFile(filepath.Join(bundleDir, "config.json"), append(b, '\n'), 0o600)
}

// Runner executes a command. It is injectable so runc invocations can be
// tested without runc installed.
type Runner func(ctx context.Context, name string, args []string) error

// Runc drives the runc OCI runtime.
type Runc struct {
	Binary string // defaults to "runc"
	Root   string // optional --root state directory
	Run    Runner // defaults to executing the command
}

func (r Runc) binary() string {
	if r.Binary == "" {
		return "runc"
	}
	return r.Binary
}

func (r Runc) base() []string {
	if r.Root == "" {
		return nil
	}
	return []string{"--root", r.Root}
}

func (r Runc) run(ctx context.Context, args []string) error {
	runner := r.Run
	if runner == nil {
		runner = defaultRunner
	}
	return runner(ctx, r.binary(), args)
}

// Create creates a container from an OCI bundle without starting its process.
func (r Runc) Create(ctx context.Context, id, bundleDir string) error {
	return r.run(ctx, append(r.base(), "create", "--bundle", bundleDir, id))
}

// Start starts the init process of a created container.
func (r Runc) Start(ctx context.Context, id string) error {
	return r.run(ctx, append(r.base(), "start", id))
}

// Kill sends a signal (e.g. "SIGTERM") to the container's init process.
func (r Runc) Kill(ctx context.Context, id, signal string) error {
	return r.run(ctx, append(r.base(), "kill", id, signal))
}

// Delete removes a container's state. With force it is killed first.
func (r Runc) Delete(ctx context.Context, id string, force bool) error {
	args := append(r.base(), "delete")
	if force {
		args = append(args, "--force")
	}
	return r.run(ctx, append(args, id))
}

func defaultRunner(ctx context.Context, name string, args []string) error {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	return cmd.Run()
}

// RunCommand returns, unstarted, `runc run` for a bundle in the foreground:
// the container's stdio is the command's, and the command exits with the
// container's exit status (128+signal when killed). The caller deletes the
// container after it exits: until then its cgroup says whether the kernel
// killed it for its memory. A runc before 1.1 cannot keep it. The command is not tied to a context: stopping a
// container goes through Kill, so the workload can shut down gracefully.
func (r Runc) RunCommand(id, bundleDir string) *exec.Cmd {
	args := append(r.base(), "run")
	if canKeep(r.binary()) {
		args = append(args, "--keep")
	}
	cmd := exec.Command(r.binary(), append(args, "--bundle", bundleDir, id)...)
	// Own process group: a signal to the agent's group (Ctrl-C) does not
	// reach runc or the workload.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	return cmd
}

var keeps sync.Map // binary -> bool

// canKeep reports whether this runc knows run --keep.
func canKeep(binary string) bool {
	if v, ok := keeps.Load(binary); ok {
		return v.(bool)
	}
	out, err := exec.Command(binary, "run", "--help").Output()
	if err != nil {
		return false // ask again next time
	}
	keep := strings.Contains(string(out), "--keep")
	keeps.Store(binary, keep)
	return keep
}

// RunCommandWithFD preserves the worker's anonymous input as container fd 3.
func (r Runc) RunCommandWithFD(id, bundleDir string, input *os.File) *exec.Cmd {
	cmd := r.RunCommand(id, bundleDir)
	cmd.Args = append(cmd.Args[:len(cmd.Args)-1], "--preserve-fds", "1", id)
	cmd.ExtraFiles = []*os.File{input}
	for _, entry := range os.Environ() {
		if !strings.HasPrefix(entry, "LISTEN_FDS=") && !strings.HasPrefix(entry, "LISTEN_PID=") {
			cmd.Env = append(cmd.Env, entry)
		}
	}
	return cmd
}

// State is the part of `runc state` Kontiner uses.
type State struct {
	ID     string `json:"id"`
	Pid    int    `json:"pid"`
	Status string `json:"status"` // creating, created, running, paused, stopped
}

// State returns the state of a container; an error means runc does not
// know it.
func (r Runc) State(ctx context.Context, id string) (State, error) {
	out, err := exec.CommandContext(ctx, r.binary(), append(r.base(), "state", id)...).Output()
	if err != nil {
		var ee *exec.ExitError
		if errors.As(err, &ee) && len(ee.Stderr) > 0 {
			return State{}, fmt.Errorf("runc state %s: %s", id, strings.TrimSpace(string(ee.Stderr)))
		}
		return State{}, fmt.Errorf("runc state %s: %w", id, err)
	}
	var st State
	if err := json.Unmarshal(out, &st); err != nil {
		return State{}, fmt.Errorf("runc state %s: %w", id, err)
	}
	return st, nil
}

// List returns the IDs of the containers runc knows under its root.
func (r Runc) List(ctx context.Context) ([]string, error) {
	if r.Root != "" {
		// runc fails on a state root that does not exist yet (a fresh
		// worker): no container can exist there.
		if _, err := os.Stat(r.Root); errors.Is(err, os.ErrNotExist) {
			return nil, nil
		}
	}
	out, err := exec.CommandContext(ctx, r.binary(), append(r.base(), "list", "--format", "json")...).Output()
	if err != nil {
		return nil, fmt.Errorf("runc list: %w", err)
	}
	var states []State
	if s := strings.TrimSpace(string(out)); s != "" && s != "null" {
		if err := json.Unmarshal(out, &states); err != nil {
			return nil, fmt.Errorf("runc list: %w", err)
		}
	}
	ids := make([]string, 0, len(states))
	for _, s := range states {
		ids = append(ids, s.ID)
	}
	return ids, nil
}
