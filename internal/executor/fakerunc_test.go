package executor

import (
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"syscall"
	"testing"

	"github.com/savana-id/kontiner/internal/runtime"
)

// TestMain doubles as a fake runc: invoked through a symlink named "runc",
// it runs the bundle's process on the host (no isolation) so the executor's
// process handling (stdio, signals, exit codes, state, delete) is exercised
// for real without root.
func TestMain(m *testing.M) {
	if filepath.Base(os.Args[0]) == "runc" {
		os.Exit(fakeRunc(os.Args[1:]))
	}
	os.Exit(m.Run())
}

type fakeState struct {
	ID     string `json:"id"`
	Pid    int    `json:"pid"`
	Status string `json:"status"`
}

// removeCgroup removes the cgroup that a test made for a container.
func removeCgroup(id string) {
	if parent := os.Getenv("FAKE_RUNC_CGROUPS"); parent != "" {
		_ = os.RemoveAll(filepath.Join(parent, id))
	}
}

func fakeRunc(args []string) int {
	root := "/run/runc"
	if len(args) >= 2 && args[0] == "--root" {
		root, args = args[1], args[2:]
	}
	if len(args) == 0 {
		return 2
	}
	stateDir := func(id string) string { return filepath.Join(root, id) }
	readState := func(id string) (fakeState, error) {
		var st fakeState
		b, err := os.ReadFile(filepath.Join(stateDir(id), "state.json"))
		if err != nil {
			return st, fmt.Errorf("container %s does not exist", id)
		}
		return st, json.Unmarshal(b, &st)
	}
	// lock keeps the end of a run and a delete apart, which are two processes.
	lock := func() (unlock func()) {
		f, err := os.OpenFile(root+".lock", os.O_CREATE|os.O_RDWR, 0o600)
		if err != nil {
			panic(err)
		}
		if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX); err != nil {
			panic(err)
		}
		return func() { f.Close() }
	}
	fail := func(err error) int { fmt.Fprintln(os.Stderr, err); return 1 }
	switch args[0] {
	case "run": // run [--keep] --bundle B ID
		if args[1] == "--help" {
			if os.Getenv("FAKE_RUNC_OLD") == "" {
				fmt.Println("   --keep   do not delete the container after it exits")
			}
			return 0
		}
		keep := args[1] == "--keep"
		if keep {
			if os.Getenv("FAKE_RUNC_OLD") != "" {
				return fail(errors.New("flag provided but not defined: -keep"))
			}
			args = args[1:]
		}
		bundle, id := args[2], args[3]
		var spec runtime.Spec
		b, err := os.ReadFile(filepath.Join(bundle, "config.json"))
		if err != nil {
			return fail(err)
		}
		if err := json.Unmarshal(b, &spec); err != nil {
			return fail(err)
		}
		rootfs := spec.Root.Path
		// Keep the spec for assertions; emulate bind mounts with symlinks.
		_ = os.MkdirAll(filepath.Join(root, "specs"), 0o700)
		_ = os.WriteFile(filepath.Join(root, "specs", id+".json"), b, 0o600)
		for _, mnt := range spec.Mounts {
			if mnt.Type == "bind" {
				dst := filepath.Join(rootfs, mnt.Destination)
				_ = os.MkdirAll(filepath.Dir(dst), 0o755)
				if err := os.Symlink(mnt.Source, dst); err != nil {
					return fail(err)
				}
			}
		}
		cmd := exec.Command(filepath.Join(rootfs, spec.Process.Args[0]), spec.Process.Args[1:]...)
		cmd.Env = append(spec.Process.Env, "ROOTFS="+rootfs)
		cmd.Dir = rootfs
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			return fail(err)
		}
		_ = os.MkdirAll(stateDir(id), 0o700)
		sb, _ := json.Marshal(fakeState{ID: id, Pid: cmd.Process.Pid, Status: "running"})
		_ = os.WriteFile(filepath.Join(stateDir(id), "state.json"), sb, 0o600)
		err = cmd.Wait()
		if keep {
			// Only while it exists: a delete can be what ended it.
			unlock := lock()
			if _, err := readState(id); err == nil {
				sb, _ := json.Marshal(fakeState{ID: id, Status: "stopped"})
				_ = os.WriteFile(filepath.Join(stateDir(id), "state.json"), sb, 0o600)
			}
			unlock()
		} else { // runc run deletes the container on exit, its cgroup too
			_ = os.RemoveAll(stateDir(id))
			removeCgroup(id)
		}
		if ws, ok := cmd.ProcessState.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
			return 128 + int(ws.Signal())
		}
		var ee *exec.ExitError
		if errors.As(err, &ee) {
			return ee.ExitCode()
		}
		return 0
	case "state":
		st, err := readState(args[1])
		if err != nil {
			return fail(err)
		}
		b, _ := json.Marshal(st)
		os.Stdout.Write(b)
		return 0
	case "kill": // kill ID SIGNAL
		st, err := readState(args[1])
		if err != nil {
			return fail(err)
		}
		sig := syscall.SIGTERM
		if strings.TrimPrefix(args[2], "SIG") == "KILL" {
			sig = syscall.SIGKILL
		}
		if st.Pid == 0 {
			return fail(errors.New("container not running"))
		}
		if err := syscall.Kill(st.Pid, sig); err != nil {
			return fail(err)
		}
		return 0
	case "delete": // delete [--force] ID
		id := args[len(args)-1]
		defer lock()()
		st, err := readState(id)
		if err != nil {
			return fail(err)
		}
		if args[1] == "--force" && st.Pid > 0 {
			_ = syscall.Kill(st.Pid, syscall.SIGKILL)
		}
		_ = os.RemoveAll(stateDir(id))
		removeCgroup(id)
		return 0
	case "list":
		ents, _ := os.ReadDir(root)
		var out []fakeState
		for _, e := range ents {
			if st, err := readState(e.Name()); err == nil {
				out = append(out, st)
			}
		}
		b, _ := json.Marshal(out)
		os.Stdout.Write(b)
		return 0
	}
	return fail(fmt.Errorf("fake runc: unsupported %v", args))
}
