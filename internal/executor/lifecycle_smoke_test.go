package executor

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/master"
)

// TestLifecycleSmoke is the KON-1.7 acceptance on a real worker (same
// requirements as TestRuncSmoke): readiness follows the probe, exit codes
// and signals are recorded, logs stay readable, and cleanup completes after
// a process fails and after an agent restart.
func TestLifecycleSmoke(t *testing.T) {
	env := newSmokeEnv(t)
	ctx := context.Background()
	assign := func(id, tag, digest string, volume string) master.Assignment {
		a := master.Assignment{
			Assignment: cluster.Assignment{InstanceID: id, ImageDigest: digest, Resources: cluster.Resources{CPUMillis: 100, MemBytes: 64 << 20}},
			Image:      env.host + "/smoke/app:" + tag,
			Spec:       manifest.WorkloadSpec{Image: env.host + "/smoke/app:" + tag, Replicas: 1},
		}
		if volume != "" {
			a.Spec.Volumes = []manifest.VolumeMount{{Name: volume, MountPath: "/data"}}
			a.Spec.Readiness = &manifest.Probe{Path: "/healthz", Port: 8080}
		}
		return a
	}
	// gone checks that nothing of a finished instance is left but its logs.
	gone := func(id string, volumes ...string) {
		t.Helper()
		if ids, _ := env.rc.List(ctx); contains(ids, id) {
			t.Errorf("%s: runc still knows the container", id)
		}
		if _, err := os.Stat(filepath.Join(env.dir, "instances", id, "rootfs")); !os.IsNotExist(err) {
			t.Errorf("%s: rootfs left (%v)", id, err)
		}
		if _, err := os.Stat("/sys/fs/cgroup/kontiner/" + id); !os.IsNotExist(err) {
			t.Errorf("%s: cgroup left (%v)", id, err)
		}
		for _, v := range volumes {
			if w, err := env.vols.Writer(v); err != nil || w != "" {
				t.Errorf("%s: volume %s still reserved by %q (%v)", id, v, w, err)
			}
		}
	}

	t.Run("readiness follows the probe", func(t *testing.T) {
		d := env.publish(t, "gated", "SMOKE_MODE=gated")
		const id = "lc-gated"
		if err := env.e.Start(ctx, assign(id, "gated", d, "lc-data")); err != nil {
			t.Fatal(err)
		}
		waitPhaseLong(t, env.e, id, instance.PhaseRunning, instance.PhaseReady, instance.PhaseFailed)
		// Running, probe failing: not ready for a while.
		time.Sleep(2 * time.Second)
		if st := status(env.e, id); st.Phase != instance.PhaseRunning || st.Ready {
			t.Fatalf("ready before the probe passed: %+v\nlogs:\n%s", st, tailLogs(env.dir, id))
		}
		// The app (container UID 1000 = host 101000) checks this file.
		ready := filepath.Join(env.vols.Path("lc-data"), "ready")
		if err := os.WriteFile(ready, nil, 0o644); err != nil {
			t.Fatal(err)
		}
		if st := waitPhaseLong(t, env.e, id, instance.PhaseReady, instance.PhaseFailed); st.Phase != instance.PhaseReady || !st.Ready {
			t.Fatalf("not ready after the probe passed: %+v", st)
		}
		// Killed from outside: the signal is recorded and cleanup runs.
		state, err := env.rc.State(ctx, id)
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Kill(state.Pid, syscall.SIGKILL); err != nil {
			t.Fatal(err)
		}
		st := waitPhaseLong(t, env.e, id, instance.PhaseFailed, instance.PhaseStopped)
		if st.Phase != instance.PhaseFailed || st.Exit == nil || st.Exit.Signal != "SIGKILL" || st.Reason != "killed by SIGKILL" || !st.VolumesUnmounted {
			t.Errorf("after SIGKILL: %+v exit=%+v", st, st.Exit)
		}
		gone(id, "lc-data")
		if !strings.Contains(tailLogs(env.dir, id), "lifecycle gated serving") {
			t.Errorf("logs:\n%s", tailLogs(env.dir, id))
		}
	})

	t.Run("exit code and logs after a failure", func(t *testing.T) {
		d := env.publish(t, "exit", "SMOKE_MODE=exit")
		const id = "lc-exit"
		if err := env.e.Start(ctx, assign(id, "exit", d, "")); err != nil {
			t.Fatal(err)
		}
		st := waitPhaseLong(t, env.e, id, instance.PhaseFailed, instance.PhaseStopped)
		if st.Phase != instance.PhaseFailed || st.Exit == nil || !st.Exit.Exited || st.Exit.Code != 7 || st.Reason != "exited with code 7" || !st.VolumesUnmounted {
			t.Errorf("status = %+v exit=%+v", st, st.Exit)
		}
		logs := tailLogs(env.dir, id)
		if !strings.Contains(logs, "stdout: lifecycle stdout line") || !strings.Contains(logs, "stderr: lifecycle stderr line") {
			t.Errorf("logs:\n%s", logs)
		}
		gone(id)
		env.e.Forget(id)
		if !strings.Contains(tailLogs(env.dir, id), "lifecycle stdout line") {
			t.Error("logs gone after Forget")
		}
	})

	t.Run("killed for running out of memory", func(t *testing.T) {
		d := env.publish(t, "oom", "SMOKE_MODE=oom")
		const id = "lc-oom"
		a := assign(id, "oom", d, "")
		a.Spec.Resources.Limits.Memory = "64Mi"
		if err := env.e.Start(ctx, a); err != nil {
			t.Fatal(err)
		}
		st := waitPhaseLong(t, env.e, id, instance.PhaseFailed, instance.PhaseStopped)
		if st.Phase != instance.PhaseFailed || st.Exit == nil || !st.Exit.OOMKilled || st.Reason != "killed: out of memory" {
			t.Errorf("status = %+v exit=%+v", st, st.Exit)
		}
		gone(id)
	})

	t.Run("cleanup after an agent restart", func(t *testing.T) {
		d := env.publish(t, "gated", "SMOKE_MODE=gated")
		const id = "lc-restart"
		if err := env.e.Start(ctx, assign(id, "gated", d, "lc-data")); err != nil {
			t.Fatal(err)
		}
		waitPhaseLong(t, env.e, id, instance.PhaseReady, instance.PhaseFailed)
		if w, _ := env.vols.Writer("lc-data"); w != id {
			t.Fatalf("volume writer = %q", w)
		}
		// A new agent process: a fresh executor over the same directories,
		// while the container is still running.
		logw := &syncBuf{}
		cfg := env.cfg
		cfg.Log = logw
		e2 := New(cfg)
		if err := e2.Recover(ctx); err != nil {
			t.Fatalf("recover: %v\n%s", err, logw.String())
		}
		st := status(e2, id)
		if st.Phase != instance.PhaseFailed || st.Reason != "agent restarted; instance cleaned up" || !st.VolumesUnmounted {
			t.Errorf("recovered status = %+v", st)
		}
		gone(id, "lc-data")
		if !strings.Contains(tailLogs(env.dir, id), "lifecycle gated serving") {
			t.Error("logs of the recovered instance are gone")
		}
		// The volume can be used again right away.
		if err := e2.Start(ctx, assign("lc-after", "gated", d, "lc-data")); err != nil {
			t.Fatal(err)
		}
		if st := waitPhaseLong(t, e2, "lc-after", instance.PhaseReady, instance.PhaseFailed); st.Phase != instance.PhaseReady {
			t.Errorf("instance after restart: %+v\nlogs:\n%s", st, tailLogs(env.dir, "lc-after"))
		}
		e2.Stop(ctx, "lc-after")
		waitPhaseLong(t, e2, "lc-after", instance.PhaseStopped, instance.PhaseFailed)
		gone("lc-after", "lc-data")
	})
}

func contains(s []string, v string) bool {
	for _, x := range s {
		if x == v {
			return true
		}
	}
	return false
}
