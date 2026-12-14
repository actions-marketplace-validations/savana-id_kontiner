package runtime

import (
	"context"
	"encoding/json"
	"os"
	"os/exec"
	"path/filepath"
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
