package executor

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"github.com/savana-id/kontiner/internal/podnet"
	"io"
	"maps"
	"net"
	"net/netip"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/agent"
	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/image"
	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/logbuf"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/runtime"
	"github.com/savana-id/kontiner/internal/volume"
)

const testDigest = "sha256:1111111111111111111111111111111111111111111111111111111111111111"

// scriptImage is a fake image whose entrypoint is a host shell script.
type scriptImage struct {
	script string
	user   string
	block  chan struct{} // non-nil: Fetch waits for it or ctx
	// stubborn: Fetch ignores ctx, so preparation finishes after a Stop.
	stubborn bool
}

func (s *scriptImage) Fetch(ctx context.Context, _ image.Reference, _ image.Digest, _ image.Platform, rootfs string) (image.Config, error) {
	if s.block != nil && s.stubborn {
		<-s.block
	} else if s.block != nil {
		select {
		case <-s.block:
		case <-ctx.Done():
			return image.Config{}, ctx.Err()
		}
	}
	files := map[string]string{
		"bin/app":    "#!/bin/sh\n" + s.script,
		"etc/passwd": "root:x:0:0::/root:/bin/sh\napp:x:1000:1001::/home/app:/bin/sh\n",
		"etc/group":  "root:x:0:\napp:x:1001:\n",
	}
	for name, body := range files {
		p := filepath.Join(rootfs, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o755); err != nil {
			return image.Config{}, err
		}
		if err := os.WriteFile(p, []byte(body), 0o755); err != nil {
			return image.Config{}, err
		}
	}
	return image.Config{Entrypoint: []string{"/bin/app"}, Env: []string{"GREETING=hi"}, User: s.user}, nil
}

type harness struct {
	t     *testing.T
	dir   string
	runc  runtime.Runc
	vols  volume.Store
	cache image.Cache
	log   *syncBuf
	execs []*Executor
}

type syncBuf struct {
	mu sync.Mutex
	b  bytes.Buffer
}

func (s *syncBuf) Write(p []byte) (int, error) { s.mu.Lock(); defer s.mu.Unlock(); return s.b.Write(p) }
func (s *syncBuf) String() string              { s.mu.Lock(); defer s.mu.Unlock(); return s.b.String() }

func newHarness(t *testing.T) *harness {
	t.Helper()
	dir := t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	bin := filepath.Join(dir, "bin", "runc")
	if err := os.MkdirAll(filepath.Dir(bin), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(self, bin); err != nil {
		t.Fatal(err)
	}
	h := &harness{t: t, dir: dir, runc: runtime.Runc{Binary: bin, Root: filepath.Join(dir, "runc")},
		vols: volume.NewStore(filepath.Join(dir, "volumes"), volume.DirSubvolumer{}), cache: image.NewCache(filepath.Join(dir, "images")),
		log: &syncBuf{}}
	t.Cleanup(func() {
		// Leave no fake container behind.
		ids, _ := h.runc.List(context.Background())
		for _, id := range ids {
			_ = h.runc.Delete(context.Background(), id, true)
		}
		// Their runs still write below dir, which is removed next.
		for _, e := range h.execs {
			e.mu.Lock()
			insts := slices.Collect(maps.Values(e.inst))
			e.mu.Unlock()
			for _, in := range insts {
				select {
				case <-in.done:
				case <-time.After(10 * time.Second):
					t.Errorf("instance %s did not end after its container was deleted", in.a.InstanceID)
				}
			}
		}
	})
	return h
}

func (h *harness) executor(img image.Fetcher) *Executor {
	vols := h.vols
	e := New(Config{
		Dir: filepath.Join(h.dir, "instances"), Runtime: h.runc,
		Puller:   image.Puller{Fetcher: img, Cache: h.cache},
		RootFS:   image.RootFS{Cache: h.cache, Snapshotter: image.CopySnapshotter{}},
		Platform: image.Platform{OS: "linux", Arch: "amd64"}, Volumes: &vols, Node: "w1",
		StopGrace: 300 * time.Millisecond, ProbeInterval: 20 * time.Millisecond,
		Probe: func(_ context.Context, pid int, get instance.HTTPGet) error {
			// The fake container shares the host network; check that the
			// probe gets the container's pid and the spec's port.
			if pid <= 0 || get.Port != 8080 {
				return errors.New("bad probe arguments")
			}
			return nil
		},
		LogOptions: logbuf.Options{}, Log: h.log,
	})
	h.execs = append(h.execs, e)
	return e
}

func assignment(id string, mod func(*master.Assignment)) master.Assignment {
	a := master.Assignment{
		Assignment: cluster.Assignment{InstanceID: id, ImageDigest: testDigest, Resources: cluster.Resources{CPUMillis: 100, MemBytes: 64 << 20}},
		Image:      "registry.lab.example/web:1",
		Spec:       manifest.WorkloadSpec{Image: "registry.lab.example/web:1", Replicas: 1},
	}
	if mod != nil {
		mod(&a)
	}
	return a
}

func status(e *Executor, id string) agent.ExecStatus {
	for _, st := range e.Instances() {
		if st.InstanceID == id {
			return st
		}
	}
	return agent.ExecStatus{}
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out waiting for %s", what)
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func waitPhase(t *testing.T, e *Executor, id string, phases ...instance.Phase) agent.ExecStatus {
	t.Helper()
	var st agent.ExecStatus
	waitFor(t, id+" to reach "+string(phases[0]), func() bool {
		st = status(e, id)
		for _, p := range phases {
			if st.Phase == p {
				return true
			}
		}
		return false
	})
	return st
}

func (h *harness) spec(id string) runtime.Spec {
	h.t.Helper()
	var s runtime.Spec
	b, err := os.ReadFile(filepath.Join(h.runc.Root, "specs", id+".json"))
	if err != nil {
		h.t.Fatal(err)
	}
	if err := json.Unmarshal(b, &s); err != nil {
		h.t.Fatal(err)
	}
	return s
}

func (h *harness) logs(id string) string {
	h.t.Helper()
	lines, err := logbuf.ReadInstanceTail(filepath.Join(h.dir, "instances", id, "logs"), 100)
	if err != nil {
		h.t.Fatal(err)
	}
	return strings.Join(lines, "\n")
}

func TestRunExitAndLogs(t *testing.T) {
	h := newHarness(t)
	e := h.executor(&scriptImage{user: "app", script: "echo \"$GREETING out\"\necho oops >&2\nexit 3\n"})
	if err := e.Start(context.Background(), assignment("web-a1", func(a *master.Assignment) {
		a.Spec.Resources.Limits = manifest.ResourceList{CPU: "500m", PIDs: 64}
	})); err != nil {
		t.Fatal(err)
	}
	st := waitPhase(t, e, "web-a1", instance.PhaseFailed)
	if st.Exit == nil || !st.Exit.Exited || st.Exit.Code != 3 || st.Reason != "exited with code 3" || !st.VolumesUnmounted {
		t.Errorf("status = %+v exit=%+v", st, st.Exit)
	}
	if l := h.logs("web-a1"); !strings.Contains(l, "stdout: hi out") || !strings.Contains(l, "stderr: oops") ||
		!strings.Contains(l, "event: started: image ") || !strings.Contains(l, "event: exited unexpectedly (exited with code 3)") {
		t.Errorf("logs:\n%s", l)
	}
	s := h.spec("web-a1")
	p := s.Process
	if p.User.UID != 1000 || p.User.GID != 1001 || !p.NoNewPrivileges || len(p.Capabilities.Bounding) != 0 || len(p.Capabilities.Effective) != 0 {
		t.Errorf("process = %+v caps=%+v", p.User, p.Capabilities)
	}
	if s.Linux.Seccomp == nil || s.Linux.CgroupsPath != "/kontiner/web-a1" || s.Hostname != "web-a1" {
		t.Errorf("linux = seccomp:%v cgroup:%q host:%q", s.Linux.Seccomp != nil, s.Linux.CgroupsPath, s.Hostname)
	}
	r := s.Linux.Resources
	if r == nil || r.Memory == nil || *r.Memory.Limit != 64<<20 || r.CPU == nil || *r.CPU.Quota != 50000 || r.Pids.Limit != 64 {
		t.Errorf("resources = %+v", r)
	}
	if _, err := os.Stat(filepath.Join(h.dir, "instances", "web-a1", "rootfs")); !os.IsNotExist(err) {
		t.Errorf("rootfs left after exit: %v", err)
	}
	// Start again: a failed instance is not restarted in place.
	_ = e.Start(context.Background(), assignment("web-a1", nil))
	if st := status(e, "web-a1"); st.Phase != instance.PhaseFailed {
		t.Errorf("restarted in place: %+v", st)
	}
	e.Forget("web-a1")
	if len(e.Instances()) != 0 {
		t.Error("not forgotten")
	}
	if !strings.Contains(h.logs("web-a1"), "oops") {
		t.Error("logs removed by Forget")
	}
}

// Data written to a volume survives the instance; the next instance sees it.
// Stop is graceful (SIGTERM) and releases the volume only after exit.
func TestStopAndVolumePersists(t *testing.T) {
	h := newHarness(t)
	script := `trap 'echo bye; exit 0' TERM
echo "$(cat "$ROOTFS/data/count" 2>/dev/null || echo 0)+1" > "$ROOTFS/data/count.new"
mv "$ROOTFS/data/count.new" "$ROOTFS/data/count"
while :; do sleep 0.05; done
`
	e := h.executor(&scriptImage{script: script})
	withVol := func(a *master.Assignment) {
		a.Spec.Volumes = []manifest.VolumeMount{{Name: "data", MountPath: "/data"}}
		a.Spec.Readiness = &manifest.Probe{Path: "/healthz", Port: 8080}
	}
	for i, id := range []string{"db-1", "db-2"} {
		if err := e.Start(context.Background(), assignment(id, withVol)); err != nil {
			t.Fatal(err)
		}
		st := waitPhase(t, e, id, instance.PhaseReady)
		if !st.Ready || st.VolumesUnmounted {
			t.Errorf("%s ready status = %+v", id, st)
		}
		if w, _ := h.vols.Writer("data"); w != id {
			t.Errorf("%s: writer = %q", id, w)
		}
		waitFor(t, "count written", func() bool {
			b, _ := os.ReadFile(filepath.Join(h.vols.Path("data"), "count"))
			return strings.Count(string(b), "+1") == i+1
		})
		if err := e.Stop(context.Background(), id); err != nil {
			t.Fatal(err)
		}
		st = waitPhase(t, e, id, instance.PhaseStopped)
		if !st.VolumesUnmounted || st.Exit == nil || st.Exit.Code != 0 {
			t.Errorf("%s stopped status = %+v exit=%+v", id, st, st.Exit)
		}
		if w, _ := h.vols.Writer("data"); w != "" {
			t.Errorf("%s: volume still held by %q", id, w)
		}
		if l := h.logs(id); !strings.Contains(l, "stdout: bye") {
			t.Errorf("%s: no graceful shutdown in logs", id)
		} else if !strings.Contains(l, "event: ready") || !strings.Contains(l, "event: stopping: SIGTERM") || !strings.Contains(l, "event: stopped (exited with code 0)") {
			t.Errorf("%s: lifecycle events missing:\n%s", id, l)
		}
	}
}

func TestStopKillsAfterGrace(t *testing.T) {
	h := newHarness(t)
	e := h.executor(&scriptImage{script: "trap '' TERM\nwhile :; do sleep 0.05; done\n"})
	_ = e.Start(context.Background(), assignment("stubborn-1", nil))
	waitPhase(t, e, "stubborn-1", instance.PhaseReady)
	start := time.Now()
	_ = e.Stop(context.Background(), "stubborn-1")
	if d := time.Since(start); d > 200*time.Millisecond {
		t.Errorf("Stop blocked for %s", d)
	}
	st := waitPhase(t, e, "stubborn-1", instance.PhaseStopped)
	if st.Exit == nil || st.Exit.Signal != "SIGKILL" || !st.VolumesUnmounted {
		t.Errorf("status = %+v exit = %+v", st, st.Exit)
	}
	if !strings.Contains(h.log.String(), "did not stop within") {
		t.Error("escalation not logged")
	}
}

func TestSingleWriter(t *testing.T) {
	h := newHarness(t)
	e := h.executor(&scriptImage{script: "while :; do sleep 0.05; done\n"})
	vol := func(a *master.Assignment) {
		a.Spec.Volumes = []manifest.VolumeMount{{Name: "shared", MountPath: "/data"}}
	}
	_ = e.Start(context.Background(), assignment("a-1", vol))
	waitPhase(t, e, "a-1", instance.PhaseReady)
	_ = e.Start(context.Background(), assignment("b-1", vol))
	st := waitPhase(t, e, "b-1", instance.PhaseFailed)
	if !strings.Contains(st.Reason, "writable attachment") || !st.VolumesUnmounted {
		t.Errorf("second writer: %+v", st)
	}
	if w, _ := h.vols.Writer("shared"); w != "a-1" {
		t.Errorf("writer = %q after the refused instance cleaned up", w)
	}
	if st := status(e, "a-1"); st.Phase != instance.PhaseReady {
		t.Errorf("first writer disturbed: %+v", st)
	}
}

func TestStartFailures(t *testing.T) {
	h := newHarness(t)
	e := h.executor(&scriptImage{script: "exit 0\n", user: "nobody-here"})
	cases := map[string]func(*master.Assignment){
		"secrets":     func(a *master.Assignment) { a.Spec.Secrets = []manifest.SecretMount{{Ref: "kv/x", MountPath: "/s"}} },
		"bad-digest":  func(a *master.Assignment) { a.ImageDigest = "sha256:nope" },
		"unknownuser": func(a *master.Assignment) { a.Spec.Volumes = []manifest.VolumeMount{{Name: "v1", MountPath: "/v"}} },
	}
	want := map[string]string{"secrets": "secrets are not supported", "bad-digest": "image digest", "unknownuser": "not in the image's /etc/passwd"}
	for id, mod := range cases {
		_ = e.Start(context.Background(), assignment(id, mod))
	}
	for id, w := range want {
		st := waitPhase(t, e, id, instance.PhaseFailed)
		if !strings.Contains(st.Reason, w) || !st.VolumesUnmounted {
			t.Errorf("%s: %+v, want reason %q", id, st, w)
		}
	}
	if _, err := os.Stat(filepath.Join(h.dir, "instances", "unknownuser", "rootfs")); !os.IsNotExist(err) {
		t.Error("rootfs left after a failed start")
	}
	if l := h.logs("bad-digest"); !strings.Contains(l, "event: failed to start: ") || !strings.Contains(l, "image digest") {
		t.Errorf("no start failure event:\n%s", l)
	}
	if ids, _ := h.runc.List(context.Background()); len(ids) != 0 {
		t.Errorf("containers left: %v", ids)
	}
	_ = e.Start(context.Background(), assignment("Bad_ID", nil))
	if st := waitPhase(t, e, "Bad_ID", instance.PhaseFailed); !strings.Contains(st.Reason, "invalid instance ID") {
		t.Errorf("bad id: %+v", st)
	}
	if _, err := os.Stat(filepath.Join(h.dir, "instances", "Bad_ID")); !os.IsNotExist(err) {
		t.Error("directory created for an invalid ID")
	}
}

// Stopping while the image is still being pulled never starts the process.
func TestStopDuringPull(t *testing.T) {
	h := newHarness(t)
	img := &scriptImage{script: "echo started\n", block: make(chan struct{})}
	e := h.executor(img)
	_ = e.Start(context.Background(), assignment("slow-1", nil))
	if st := status(e, "slow-1"); st.Phase != instance.PhaseStarting {
		t.Fatalf("status = %+v", st)
	}
	_ = e.Stop(context.Background(), "slow-1")
	st := waitPhase(t, e, "slow-1", instance.PhaseStopped)
	if !st.VolumesUnmounted || st.Exit != nil {
		t.Errorf("status = %+v", st)
	}
	if _, err := os.Stat(filepath.Join(h.runc.Root, "specs", "slow-1.json")); !os.IsNotExist(err) {
		t.Error("container ran after Stop")
	}
}

// After the agent dies, a new agent deletes the leftover container,
// releases its volume, and reports the instance Failed.
func TestRecoverAfterAgentRestart(t *testing.T) {
	h := newHarness(t)
	img := &scriptImage{script: "while :; do sleep 0.05; done\n"}
	old := h.executor(img)
	_ = old.Start(context.Background(), assignment("orphan-1", func(a *master.Assignment) {
		a.Spec.Volumes = []manifest.VolumeMount{{Name: "keep", MountPath: "/data"}}
	}))
	waitPhase(t, old, "orphan-1", instance.PhaseReady)
	st, err := h.runc.State(context.Background(), "orphan-1")
	if err != nil {
		t.Fatal(err)
	}

	fresh := h.executor(img) // the old executor is abandoned, as on a crash
	if err := fresh.Recover(context.Background()); err != nil {
		t.Fatal(err)
	}
	got := status(fresh, "orphan-1")
	if got.Phase != instance.PhaseFailed || !got.VolumesUnmounted || !strings.Contains(got.Reason, "agent restarted") {
		t.Errorf("recovered status = %+v", got)
	}
	if _, err := h.runc.State(context.Background(), "orphan-1"); err == nil {
		t.Error("container still known to runc")
	}
	waitFor(t, "workload process gone", func() bool { return processGone(st.Pid) })
	if w, _ := h.vols.Writer("keep"); w != "" {
		t.Errorf("volume still held by %q", w)
	}
	if _, err := os.Stat(filepath.Join(h.dir, "instances", "orphan-1", "rootfs")); !os.IsNotExist(err) {
		t.Error("rootfs left")
	}
	// The master's assignment for it stays failed (no restart in place),
	// and it can be forgotten.
	_ = fresh.Start(context.Background(), assignment("orphan-1", nil))
	if got := status(fresh, "orphan-1"); got.Phase != instance.PhaseFailed {
		t.Errorf("restarted after recovery: %+v", got)
	}
	fresh.Forget("orphan-1")
	if len(fresh.Instances()) != 0 {
		t.Error("not forgotten")
	}
}

// A teardown that cannot release the volume keeps reporting it attached,
// is not forgotten, and is retried by Stop.
func TestTeardownFailureKeepsVolumeAttached(t *testing.T) {
	h := newHarness(t)
	e := h.executor(&scriptImage{script: "while :; do sleep 0.05; done\n"})
	_ = e.Start(context.Background(), assignment("held-1", func(a *master.Assignment) {
		a.Spec.Volumes = []manifest.VolumeMount{{Name: "vol", MountPath: "/data"}}
	}))
	waitPhase(t, e, "held-1", instance.PhaseReady)
	// The reservation becomes unreadable: the executor cannot tell whether
	// it still holds the volume, so it must not report it released.
	lock := filepath.Join(h.dir, "volumes", "vol", "writer.lock")
	orig, _ := os.ReadFile(lock)
	if err := os.WriteFile(lock, []byte(`garbage`), 0o600); err != nil {
		t.Fatal(err)
	}
	_ = e.Stop(context.Background(), "held-1")
	st := waitPhase(t, e, "held-1", instance.PhaseStopped)
	if st.VolumesUnmounted || !strings.Contains(st.Reason, "teardown incomplete") {
		t.Errorf("status = %+v", st)
	}
	e.Forget("held-1")
	if len(e.Instances()) != 1 {
		t.Error("forgotten with volumes attached")
	}
	if err := os.WriteFile(lock, orig, 0o600); err != nil {
		t.Fatal(err)
	}
	if err := e.Stop(context.Background(), "held-1"); err != nil {
		t.Fatalf("retry: %v", err)
	}
	if st := status(e, "held-1"); !st.VolumesUnmounted || st.Reason != "" {
		t.Errorf("after retry: %+v", st)
	}
	if w, _ := h.vols.Writer("vol"); w != "" {
		t.Errorf("volume still held by %q after retry", w)
	}
	e.Forget("held-1")
	if len(e.Instances()) != 0 {
		t.Error("not forgotten after a successful retry")
	}
}

func processGone(pid int) bool {
	b, err := os.ReadFile(filepath.Join("/proc", strconv.Itoa(pid), "stat"))
	if err != nil {
		return true
	}
	f := strings.Fields(string(b))
	return len(f) > 2 && f[2] == "Z" // zombie: exited, not yet reaped
}

// A Stop that arrives after preparation began but before the process
// started (the pull ignores cancellation) still prevents the start.
func TestStopBetweenPrepareAndStart(t *testing.T) {
	h := newHarness(t)
	img := &scriptImage{script: "while :; do sleep 0.05; done\n", block: make(chan struct{}), stubborn: true}
	e := h.executor(img)
	_ = e.Start(context.Background(), assignment("late-1", nil))
	_ = e.Stop(context.Background(), "late-1")
	close(img.block)
	st := waitPhase(t, e, "late-1", instance.PhaseStopped, instance.PhaseReady, instance.PhaseRunning)
	if st.Phase != instance.PhaseStopped || !st.VolumesUnmounted {
		t.Errorf("status = %+v", st)
	}
	if ids, _ := h.runc.List(context.Background()); len(ids) != 0 {
		t.Errorf("container started after Stop: %v", ids)
	}
}

// With a user namespace, the instance and volume directories become
// searchable (not listable) by the namespace's root.
func TestUserNSDirsTraversable(t *testing.T) {
	h := newHarness(t)
	e := h.executor(&scriptImage{script: "while :; do sleep 0.05; done\n"})
	e.cfg.UserNS = &runtime.IDMap{HostUID: 100000, HostGID: 100000, Size: 65536}
	_ = e.Start(context.Background(), assignment("ns-1", func(a *master.Assignment) {
		a.Spec.Volumes = []manifest.VolumeMount{{Name: "nsvol", MountPath: "/data"}}
	}))
	waitPhase(t, e, "ns-1", instance.PhaseReady)
	for _, d := range []string{filepath.Join(h.dir, "instances"), filepath.Join(h.dir, "instances", "ns-1"), filepath.Join(h.dir, "volumes", "nsvol")} {
		fi, err := os.Stat(d)
		if err != nil {
			t.Fatal(err)
		}
		if m := fi.Mode().Perm(); m&0o001 == 0 || m&0o004 != 0 {
			t.Errorf("%s mode %v: want searchable, not listable, by others", d, m)
		}
	}
	_ = e.Stop(context.Background(), "ns-1")
	waitPhase(t, e, "ns-1", instance.PhaseStopped)
}

// The longest ID the master or standalone controller generates
// (<63-char box>-<63-char workload>-<8 hex>) is accepted.
func TestInstanceIDLimit(t *testing.T) {
	id := strings.Repeat("b", 63) + "-" + strings.Repeat("w", 63) + "-0123abcd"
	if len(id) != 136 || !instanceIDRE.MatchString(id) {
		t.Errorf("%d-char ID refused", len(id))
	}
	for _, bad := range []string{"../x", "A-b", "-a", "a-", strings.Repeat("a", 161)} {
		if instanceIDRE.MatchString(bad) {
			t.Errorf("%q accepted", bad)
		}
	}
}

// Dial reaches a ready instance's port from inside its namespace (the
// fake container shares the host network: checked through NetnsDial's
// arguments) and refuses an instance that is not ready.
func TestDialReadyInstance(t *testing.T) {
	h := newHarness(t)
	srv, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer srv.Close()
	go func() {
		for {
			c, err := srv.Accept()
			if err != nil {
				return
			}
			c.Write([]byte("hello"))
			c.Close()
		}
	}()
	var gotPid int
	var gotAddr string
	e := h.executor(&scriptImage{user: "app", script: "while :; do sleep 0.05; done\n"})
	e.cfg.CgroupParent = "/kontiner-bootstrap"
	e.cfg.NetnsDial = func(ctx context.Context, pid int, network, addr string) (net.Conn, error) {
		gotPid, gotAddr = pid, addr
		var d net.Dialer
		return d.DialContext(ctx, network, srv.Addr().String())
	}
	if _, err := e.Dial(context.Background(), "reg-a1", 5000); !errors.Is(err, ErrNotReady) {
		t.Errorf("unknown instance: %v", err)
	}
	if err := e.Start(context.Background(), assignment("reg-a1", nil)); err != nil {
		t.Fatal(err)
	}
	waitPhase(t, e, "reg-a1", instance.PhaseReady)
	c, err := e.Dial(context.Background(), "reg-a1", 5000)
	if err != nil {
		t.Fatal(err)
	}
	b, _ := io.ReadAll(c)
	c.Close()
	if string(b) != "hello" || gotPid <= 0 || gotAddr != "127.0.0.1:5000" {
		t.Errorf("read %q pid=%d addr=%s", b, gotPid, gotAddr)
	}
	if cg := h.spec("reg-a1").Linux.CgroupsPath; cg != "/kontiner-bootstrap/reg-a1" {
		t.Errorf("cgroup = %s", cg)
	}
	e.Stop(context.Background(), "reg-a1")
	waitPhase(t, e, "reg-a1", instance.PhaseStopped)
	if _, err := e.Dial(context.Background(), "reg-a1", 5000); !errors.Is(err, ErrNotReady) {
		t.Errorf("stopped instance: %v", err)
	}
}

// A volume that was moved is mounted only at the generation the master
// placed it with: a stale copy is refused and released, a missing one is
// not created empty, and the current one runs.
func TestMovedVolumeGeneration(t *testing.T) {
	h := newHarness(t)
	e := h.executor(&scriptImage{script: "while :; do sleep 0.05; done\n"})
	if _, err := h.vols.Create(context.Background(), "data", "w1"); err != nil {
		t.Fatal(err)
	}
	cur, _ := h.vols.Get("data")
	with := func(name string, gen uint64) func(*master.Assignment) {
		return func(a *master.Assignment) {
			a.Spec.Volumes = []manifest.VolumeMount{{Name: name, MountPath: "/data"}}
			a.VolumeGenerations = map[string]uint64{name: gen}
		}
	}
	_ = e.Start(context.Background(), assignment("stale-1", with("data", cur.Generation+1)))
	st := waitPhase(t, e, "stale-1", instance.PhaseFailed)
	if !strings.Contains(st.Reason, "stale copy, not mounted") || !st.VolumesUnmounted {
		t.Errorf("stale copy: %+v", st)
	}
	if w, _ := h.vols.Writer("data"); w != "" {
		t.Errorf("stale attempt kept the reservation: %q", w)
	}
	_ = e.Start(context.Background(), assignment("missing-1", with("gone", 3)))
	st = waitPhase(t, e, "missing-1", instance.PhaseFailed)
	if !strings.Contains(st.Reason, "not creating it empty") || h.vols.Exists("gone") {
		t.Errorf("missing moved volume: %+v exists=%v", st, h.vols.Exists("gone"))
	}
	_ = e.Start(context.Background(), assignment("ok-1", with("data", cur.Generation)))
	if st := waitPhase(t, e, "ok-1", instance.PhaseReady, instance.PhaseFailed); st.Phase != instance.PhaseReady {
		t.Errorf("current generation refused: %+v", st)
	}
}

// A volume made ahead of time (kt volume create) takes the image's
// mode for its mount path on first mount, like one the executor creates;
// a volume already in use keeps what its workload made of it.
func TestEnsureVolumePreparesPreCreated(t *testing.T) {
	h := newHarness(t)
	e := h.executor(&scriptImage{})
	rootfs := filepath.Join(h.dir, "rootfs")
	if err := os.MkdirAll(filepath.Join(rootfs, "data"), 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.Chmod(filepath.Join(rootfs, "data"), 0o777|os.ModeSticky); err != nil {
		t.Fatal(err)
	}
	mode := func(name string) os.FileMode {
		t.Helper()
		fi, err := os.Stat(h.vols.Path(name))
		if err != nil {
			t.Fatal(err)
		}
		return fi.Mode() & (os.ModePerm | os.ModeSticky)
	}
	ctx := context.Background()

	if _, err := h.vols.CreateUnprepared(ctx, "pre", "w1"); err != nil {
		t.Fatal(err)
	}
	if err := e.ensureVolume(ctx, "pre", rootfs, "/data"); err != nil {
		t.Fatal(err)
	}
	if m := mode("pre"); m != 0o777|os.ModeSticky {
		t.Errorf("pre-created volume mode %v, want the image's %v", m, 0o777|os.ModeSticky)
	}
	if v, err := h.vols.Get("pre"); err != nil || v.Unprepared {
		t.Errorf("still unprepared after first mount: %+v %v", v, err)
	}

	// Prepared once: a later mount leaves the volume as its workload left it.
	if err := os.Chmod(h.vols.Path("pre"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := e.ensureVolume(ctx, "pre", rootfs, "/data"); err != nil {
		t.Fatal(err)
	}
	if m := mode("pre"); m != 0o700 {
		t.Errorf("prepared volume changed on remount: %v", m)
	}
}

// A Workload's user overrides the image's: an image that starts as root to
// switch users itself cannot do so without capabilities.
func TestWorkloadUserOverridesImage(t *testing.T) {
	h := newHarness(t)
	e := h.executor(&scriptImage{script: "exit 0\n"}) // image runs as root
	for id, c := range map[string]struct {
		user     string
		uid, gid uint32
	}{"u-none": {"", 0, 0}, "u-name": {"app", 1000, 1001}, "u-group": {"app:root", 1000, 0}, "u-num": {"4242:7", 4242, 7}} {
		if err := e.Start(context.Background(), assignment(id, func(a *master.Assignment) { a.Spec.User = c.user })); err != nil {
			t.Fatal(err)
		}
		waitPhase(t, e, id, instance.PhaseFailed) // exit 0 still ends the instance
		if u := h.spec(id).Process.User; u.UID != c.uid || u.GID != c.gid {
			t.Errorf("user %q: got %d:%d, want %d:%d", c.user, u.UID, u.GID, c.uid, c.gid)
		}
	}
}

type fakeNet struct {
	mu       sync.Mutex
	attached map[string]string
	detached []string
}

func (f *fakeNet) Attach(id, box, dir string) (podnet.Attachment, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	if f.attached == nil {
		f.attached = map[string]string{}
	}
	f.attached[id] = dir
	resolv := filepath.Join(dir, "resolv.conf")
	_ = os.WriteFile(resolv, []byte("nameserver 10.88.0.1\n"), 0o644)
	return podnet.Attachment{IP: netip.MustParsePrefix("10.88.0.7/24"), Gateway: netip.MustParseAddr("10.88.0.1"),
		HostVeth: "kvtest", HookArgs: []string{"/usr/local/bin/kt", "worker", "net-attach", "--veth", "kvtest"}, ResolvConf: resolv}, nil
}

func (f *fakeNet) Detach(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.detached = append(f.detached, id)
	return nil
}

// With a network, the bundle runs the attach hook before the process,
// resolv.conf points at the internal DNS, the status carries the address,
// and teardown frees it.
func TestNetworkAttachment(t *testing.T) {
	h := newHarness(t)
	e := h.executor(&scriptImage{script: "exit 0\n"})
	net := &fakeNet{}
	e.cfg.Net = net
	if err := e.Start(context.Background(), assignment("net-1", nil)); err != nil {
		t.Fatal(err)
	}
	st := waitPhase(t, e, "net-1", instance.PhaseFailed)
	if st.IP != "10.88.0.7" {
		t.Errorf("status IP %q", st.IP)
	}
	s := h.spec("net-1")
	if s.Hooks == nil || len(s.Hooks.CreateRuntime) != 1 || s.Hooks.CreateRuntime[0].Path != "/usr/local/bin/kt" ||
		s.Hooks.CreateRuntime[0].Args[2] != "net-attach" {
		t.Errorf("hooks %+v", s.Hooks)
	}
	found := false
	for _, m := range s.Mounts {
		if m.Destination == "/etc/resolv.conf" && strings.HasSuffix(m.Source, "net-1/resolv.conf") && slices.Contains(m.Options, "ro") {
			found = true
		}
	}
	if !found {
		t.Errorf("no read-only resolv.conf mount: %+v", s.Mounts)
	}
	net.mu.Lock()
	defer net.mu.Unlock()
	if !slices.Contains(net.detached, "net-1") {
		t.Errorf("address not released at teardown: %v", net.detached)
	}
}

// Workload files are written under the instance and bind-mounted read-only.
func TestWorkloadFilesMounted(t *testing.T) {
	h := newHarness(t)
	e := h.executor(&scriptImage{script: "exit 0\n"})
	files := []manifest.File{{Path: "/etc/app/app.conf", Content: "a = 1\n"}, {Path: "/etc/other", Content: ""}}
	if err := e.Start(context.Background(), assignment("f1", func(a *master.Assignment) { a.Spec.Files = files })); err != nil {
		t.Fatal(err)
	}
	waitPhase(t, e, "f1", instance.PhaseFailed)
	found := 0
	for _, m := range h.spec("f1").Mounts {
		for _, f := range files {
			if m.Destination != f.Path {
				continue
			}
			found++
			if !slices.Contains(m.Options, "ro") || m.Type != "bind" {
				t.Errorf("%s: options %v", f.Path, m.Options)
			}
			raw, err := os.ReadFile(m.Source)
			if err != nil || string(raw) != f.Content {
				t.Errorf("%s: content %q, %v", f.Path, raw, err)
			}
			if fi, _ := os.Stat(m.Source); fi.Mode().Perm() != 0o444 {
				t.Errorf("%s: mode %v", f.Path, fi.Mode().Perm())
			}
		}
	}
	if found != len(files) {
		t.Fatalf("mounted %d of %d files", found, len(files))
	}
}

func TestMergeEnv(t *testing.T) {
	got := mergeEnv([]string{"PATH=/bin", "LANG=C", "HOME=/root"},
		[]manifest.EnvVar{{Name: "LANG", Value: "en_US.UTF-8"}, {Name: "APP_MODE", Value: "a=b"}})
	want := []string{"PATH=/bin", "LANG=en_US.UTF-8", "HOME=/root", "APP_MODE=a=b"}
	if !slices.Equal(got, want) {
		t.Fatalf("got %q, want %q", got, want)
	}
}

// The workload's env reaches the container process.
func TestWorkloadEnv(t *testing.T) {
	h := newHarness(t)
	e := h.executor(&scriptImage{script: "exit 0\n"})
	if err := e.Start(context.Background(), assignment("env1", func(a *master.Assignment) {
		a.Spec.Env = []manifest.EnvVar{{Name: "GREETING", Value: "hello world"}}
	})); err != nil {
		t.Fatal(err)
	}
	waitPhase(t, e, "env1", instance.PhaseFailed)
	env := h.spec("env1").Process.Env
	if !slices.Contains(env, "GREETING=hello world") || !slices.ContainsFunc(env, func(s string) bool { return strings.HasPrefix(s, "PATH=") }) {
		t.Fatalf("env = %q", env)
	}
}

func TestProcessArgs(t *testing.T) {
	ep, cmd := []string{"/entry"}, []string{"serve"}
	for _, c := range []struct {
		command, args, want []string
	}{
		{nil, nil, []string{"/entry", "serve"}},
		{nil, []string{"migrate"}, []string{"/entry", "migrate"}},
		{[]string{"/bin/sh", "-c"}, nil, []string{"/bin/sh", "-c"}},
		{[]string{"/bin/sh", "-c"}, []string{"echo hi"}, []string{"/bin/sh", "-c", "echo hi"}},
	} {
		if got := processArgs(ep, cmd, c.command, c.args); !slices.Equal(got, c.want) {
			t.Errorf("command %q args %q: %q, want %q", c.command, c.args, got, c.want)
		}
	}
}
