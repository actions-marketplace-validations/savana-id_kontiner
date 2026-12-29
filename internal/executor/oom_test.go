package executor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/savana-id/kontiner/internal/instance"
)

// Only the kernel's count of the instance's own cgroup makes a failure an OOM
// kill: SIGKILL alone does not.
func TestOOMKilled(t *testing.T) {
	const kill, count = "kill -9 $$\n", "low 0\nmax 9\noom 2\noom_kill "
	for _, c := range []struct {
		name, script, events string
		oom                  bool
		reason               string
	}{
		{"killed for memory", kill, count + "1\n", true, "killed: out of memory"},
		{"a child killed for memory, and the program gives up", "exit 1\n", count + "1\n", true, "killed: out of memory"},
		{"a plain SIGKILL", kill, count + "0\n", false, "killed by SIGKILL"},
		{"SIGKILL, and no cgroup to read", kill, "", false, "killed by SIGKILL"},
		{"a child killed for memory, and the program ends well", "exit 0\n", count + "1\n", false, "exited with code 0"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := newHarness(t)
			e := h.executor(&scriptImage{user: "app", script: c.script})
			e.cfg.CgroupRoot = t.TempDir()
			t.Setenv("FAKE_RUNC_CGROUPS", filepath.Join(e.cfg.CgroupRoot, e.cfg.CgroupParent))
			write := func(id, events string) {
				dir := filepath.Join(e.cfg.CgroupRoot, e.cfg.CgroupParent, id)
				if err := os.MkdirAll(dir, 0o755); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(dir, "memory.events"), []byte(events), 0o644); err != nil {
					t.Fatal(err)
				}
			}
			if c.events != "" {
				write("web-a1", c.events)
			}
			write("web-b2", count+"3\n") // another instance's
			if err := e.Start(context.Background(), assignment("web-a1", nil)); err != nil {
				t.Fatal(err)
			}
			st := waitPhase(t, e, "web-a1", instance.PhaseFailed)
			if st.Exit == nil || st.Exit.OOMKilled != c.oom || st.Reason != c.reason {
				t.Errorf("reason %q, exit %+v", st.Reason, st.Exit)
			}
			if logged := strings.Contains(h.logs("web-a1"), "event: killed: out of memory (limit"); logged != c.oom {
				t.Errorf("logs:\n%s", h.logs("web-a1"))
			}
			if ids, _ := h.runc.List(context.Background()); len(ids) != 0 {
				t.Errorf("containers left: %v", ids)
			}
			if _, err := os.Stat(filepath.Join(e.cfg.CgroupRoot, e.cfg.CgroupParent, "web-a1")); !os.IsNotExist(err) {
				t.Errorf("cgroup left: %v", err)
			}
		})
	}
}

// An instance that was asked to stop was not lost to a lack of memory.
func TestOOMKilledWhileStopping(t *testing.T) {
	h := newHarness(t)
	e := h.executor(&scriptImage{user: "app", script: "trap '' TERM\nwhile :; do sleep 0.05; done\n"})
	e.cfg.CgroupRoot = t.TempDir()
	dir := filepath.Join(e.cfg.CgroupRoot, e.cfg.CgroupParent, "web-a1")
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "memory.events"), []byte("oom_kill 1\n"), 0o644); err != nil {
		t.Fatal(err)
	}
	if err := e.Start(context.Background(), assignment("web-a1", nil)); err != nil {
		t.Fatal(err)
	}
	waitPhase(t, e, "web-a1", instance.PhaseRunning, instance.PhaseReady)
	_ = e.Stop(context.Background(), "web-a1")
	st := waitPhase(t, e, "web-a1", instance.PhaseStopped)
	if st.Exit != nil && st.Exit.OOMKilled || st.Reason != "" {
		t.Errorf("reason %q, exit %+v", st.Reason, st.Exit)
	}
}

// A runc that cannot keep the container still runs it; only the cause is lost.
func TestOOMKilledWithOldRunc(t *testing.T) {
	t.Setenv("FAKE_RUNC_OLD", "1")
	h := newHarness(t)
	e := h.executor(&scriptImage{user: "app", script: "kill -9 $$\n"})
	if err := e.Start(context.Background(), assignment("web-a1", nil)); err != nil {
		t.Fatal(err)
	}
	if st := waitPhase(t, e, "web-a1", instance.PhaseFailed); st.Reason != "killed by SIGKILL" || st.Exit == nil || st.Exit.OOMKilled {
		t.Errorf("reason %q, exit %+v", st.Reason, st.Exit)
	}
}
