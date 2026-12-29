package executor

// Real runc smoke test (KON-1.2/1.4/1.5/1.6 acceptance). It needs root and
// runc, and runs only when asked:
//
//	sudo KONTINER_RUNC_SMOKE=1 KONTINER_SMOKE_DIR=/mnt/btrfs/smoke \
//	    go test ./internal/executor -run TestRuncSmoke -v
//
// KONTINER_SMOKE_DIR should be on Btrfs (volumes become subvolumes); set
// KONTINER_SMOKE_ALLOW_NON_BTRFS=1 to run it elsewhere with plain dirs.

import (
	"archive/tar"
	"bytes"
	"context"
	"fmt"
	"io"
	"log"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	goruntime "runtime"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/google/go-containerregistry/pkg/name"
	ggcrregistry "github.com/google/go-containerregistry/pkg/registry"
	v1 "github.com/google/go-containerregistry/pkg/v1"
	"github.com/google/go-containerregistry/pkg/v1/empty"
	"github.com/google/go-containerregistry/pkg/v1/mutate"
	"github.com/google/go-containerregistry/pkg/v1/remote"
	"github.com/google/go-containerregistry/pkg/v1/tarball"
	"golang.org/x/sys/unix"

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

// smokeApp reports what it sees, serves /healthz, counts starts in the
// volume, and exits 0 on SIGTERM.
const smokeApp = `package main

import (
	"fmt"
	"net/http"
	"os"
	"os/signal"
	"strings"
	"syscall"
)

func main() {
	switch os.Getenv("SMOKE_MODE") {
	case "exit":
		// A failing process: output on both streams, then exit code 7.
		fmt.Println("lifecycle stdout line")
		fmt.Fprintln(os.Stderr, "lifecycle stderr line")
		os.Exit(7)
	case "oom":
		// More memory than the instance may use.
		var keep [][]byte
		for {
			b := make([]byte, 1<<20)
			for i := range b {
				b[i] = 1
			}
			keep = append(keep, b)
		}
	case "gated":
		// Ready only once the host creates /data/ready.
		http.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) {
			if _, err := os.Stat("/data/ready"); err != nil {
				w.WriteHeader(http.StatusServiceUnavailable)
				return
			}
			w.Write([]byte("ok"))
		})
		fmt.Println("lifecycle gated serving")
		http.ListenAndServe(":8080", nil)
		return
	}
	fmt.Printf("check pid=%d\n", os.Getpid())
	fmt.Printf("check uid=%d gid=%d\n", os.Getuid(), os.Getgid())
	h, _ := os.Hostname()
	fmt.Printf("check hostname=%s\n", h)
	st, _ := os.ReadFile("/proc/self/status")
	for _, l := range strings.Split(string(st), "\n") {
		if strings.HasPrefix(l, "CapEff:") || strings.HasPrefix(l, "CapBnd:") || strings.HasPrefix(l, "NoNewPrivs:") || strings.HasPrefix(l, "Seccomp:") {
			f := strings.Fields(l)
			fmt.Printf("check %s=%s\n", strings.TrimSuffix(f[0], ":"), f[1])
		}
	}
	_, _, errno := syscall.RawSyscall(syscall.SYS_UNSHARE, syscall.CLONE_NEWUSER, 0, 0)
	fmt.Printf("check unshare=%d\n", errno)
	b, _ := os.ReadFile("/data/count")
	n := len(b) + 1
	if err := os.WriteFile("/data/count", []byte(strings.Repeat("x", n)), 0o644); err != nil {
		fmt.Printf("check volume-error=%v\n", err)
	}
	fmt.Printf("check starts=%d\n", n)
	if err := os.WriteFile("/rootfs-write-test", []byte("ok"), 0o644); err != nil {
		fmt.Printf("check rootfs-write=%v\n", err)
	}
	http.HandleFunc("/healthz", func(w http.ResponseWriter, r *http.Request) { w.Write([]byte("ok")) })
	go http.ListenAndServe(":8080", nil)
	sig := make(chan os.Signal, 1)
	signal.Notify(sig, syscall.SIGTERM)
	<-sig
	fmt.Println("check bye=1")
}
`

func TestRuncSmoke(t *testing.T) {
	env := newSmokeEnv(t)
	dir, host, rc, vols, e := env.dir, env.host, env.rc, env.vols, env.e
	h := env.digest
	btrfs := env.btrfs

	run := func(id string, wantStarts int) {
		a := master.Assignment{
			Assignment: cluster.Assignment{InstanceID: id, ImageDigest: h, Resources: cluster.Resources{CPUMillis: 250, MemBytes: 64 << 20}},
			Image:      host + "/smoke/app:1",
			Spec: manifest.WorkloadSpec{Image: host + "/smoke/app:1", Replicas: 1,
				Resources: manifest.Resources{Limits: manifest.ResourceList{CPU: "500m", PIDs: 128}},
				Volumes:   []manifest.VolumeMount{{Name: "smoke-data", MountPath: "/data"}},
				Readiness: &manifest.Probe{Path: "/healthz", Port: 8080}},
		}
		if err := e.Start(context.Background(), a); err != nil {
			t.Fatal(err)
		}
		st := waitPhaseLong(t, e, id, instance.PhaseReady, instance.PhaseFailed)
		if st.Phase != instance.PhaseReady {
			t.Fatalf("%s did not become ready: %+v\nlogs:\n%s", id, st, tailLogs(dir, id))
		}
		state, err := rc.State(context.Background(), id)
		if err != nil {
			t.Fatal(err)
		}
		pid := state.Pid
		// Namespaces differ from the host's.
		for _, ns := range []string{"pid", "net", "mnt", "uts", "ipc", "user", "cgroup"} {
			self, _ := os.Readlink("/proc/self/ns/" + ns)
			theirs, err := os.Readlink(fmt.Sprintf("/proc/%d/ns/%s", pid, ns))
			if err != nil || self == theirs {
				t.Errorf("%s namespace not separate (%s vs %s, %v)", ns, self, theirs, err)
			}
		}
		// User namespace mapping and host-side IDs.
		um, _ := os.ReadFile(fmt.Sprintf("/proc/%d/uid_map", pid))
		if f := strings.Fields(string(um)); len(f) != 3 || f[0] != "0" || f[1] != "100000" || f[2] != "65536" {
			t.Errorf("uid_map = %q", um)
		}
		if uid := hostUID(t, pid); uid != "101000" {
			t.Errorf("host uid of the workload = %s, want 101000", uid)
		}
		// cgroup v2 limits, read on the host.
		cg := cgroupDir(t, pid)
		for file, want := range map[string]string{"memory.max": "67108864", "cpu.max": "50000 100000", "pids.max": "128"} {
			b, err := os.ReadFile(filepath.Join(cg, file))
			if err != nil || strings.TrimSpace(string(b)) != want {
				t.Errorf("%s = %q (%v), want %q", file, strings.TrimSpace(string(b)), err, want)
			}
		}
		if err := e.Stop(context.Background(), id); err != nil {
			t.Fatal(err)
		}
		st = waitPhaseLong(t, e, id, instance.PhaseStopped, instance.PhaseFailed)
		if st.Phase != instance.PhaseStopped || !st.VolumesUnmounted || st.Exit == nil || st.Exit.Code != 0 {
			t.Errorf("%s stop: %+v exit=%+v", id, st, st.Exit)
		}
		logs := tailLogs(dir, id)
		for _, want := range []string{
			"check pid=1", "check uid=1000 gid=1000", "check hostname=" + id,
			"check CapEff=0000000000000000", "check CapBnd=0000000000000000", "check NoNewPrivs=1", "check Seccomp=2",
			"check unshare=1", fmt.Sprintf("check starts=%d", wantStarts), "check bye=1",
		} {
			if !strings.Contains(logs, want) {
				t.Errorf("%s: logs lack %q", id, want)
			}
		}
		if strings.Contains(logs, "volume-error") || strings.Contains(logs, "rootfs-write=") {
			t.Errorf("%s: write failed:\n%s", id, logs)
		}
		// Teardown: no container, cgroup, rootfs, or reservation left.
		if ids, _ := rc.List(context.Background()); len(ids) != 0 {
			t.Errorf("containers left: %v", ids)
		}
		if _, err := os.Stat(cg); !os.IsNotExist(err) {
			t.Errorf("cgroup %s left: %v", cg, err)
		}
		if _, err := os.Stat(filepath.Join(dir, "instances", id, "rootfs")); !os.IsNotExist(err) {
			t.Errorf("rootfs left: %v", err)
		}
		if w, _ := vols.Writer("smoke-data"); w != "" {
			t.Errorf("volume still reserved by %s", w)
		}
		e.Forget(id)
	}
	run("smoke-1", 1)
	run("smoke-2", 2) // a new instance sees the first one's data

	fi, err := os.Stat(filepath.Join(vols.Path("smoke-data"), "count"))
	if err != nil {
		t.Fatal(err)
	}
	if st, ok := fi.Sys().(*syscall.Stat_t); !ok || st.Uid != 101000 {
		t.Errorf("volume file owner: %+v, want host uid 101000", fi.Sys())
	}
	if btrfs {
		var st unix.Stat_t
		if err := unix.Stat(vols.Path("smoke-data"), &st); err != nil || st.Ino != 256 {
			t.Errorf("volume is not a btrfs subvolume (inode %d, %v)", st.Ino, err)
		}
	}
}

func onBtrfsFS(path string) bool {
	var st unix.Statfs_t
	return unix.Statfs(path, &st) == nil && st.Type == unix.BTRFS_SUPER_MAGIC
}

func buildSmokeApp(t *testing.T) []byte {
	t.Helper()
	src := t.TempDir()
	if err := os.WriteFile(filepath.Join(src, "main.go"), []byte(smokeApp), 0o644); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(src, "go.mod"), []byte("module smokeapp\n\ngo 1.22\n"), 0o644)
	goBin := filepath.Join(goruntime.GOROOT(), "bin", "go")
	out := filepath.Join(src, "app")
	cmd := exec.Command(goBin, "build", "-o", out, ".")
	cmd.Dir = src
	cmd.Env = append(os.Environ(), "CGO_ENABLED=0", "GOFLAGS=", "GOCACHE="+filepath.Join(src, ".cache"))
	if b, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build smoke app: %v\n%s", err, b)
	}
	b, err := os.ReadFile(out)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func smokeLayer(t *testing.T, app []byte) v1.Layer {
	t.Helper()
	var buf bytes.Buffer
	tw := tar.NewWriter(&buf)
	add := func(h *tar.Header, body []byte) {
		h.Size = int64(len(body))
		if err := tw.WriteHeader(h); err != nil {
			t.Fatal(err)
		}
		tw.Write(body)
	}
	for _, d := range []string{"bin/", "etc/", "tmp/", "proc/", "sys/", "dev/"} {
		mode := int64(0o755)
		if d == "tmp/" {
			mode = 0o1777
		}
		add(&tar.Header{Name: d, Typeflag: tar.TypeDir, Mode: mode}, nil)
	}
	// The volume mounted here takes this owner on first use.
	add(&tar.Header{Name: "data/", Typeflag: tar.TypeDir, Mode: 0o750, Uid: 1000, Gid: 1000}, nil)
	add(&tar.Header{Name: "bin/app", Typeflag: tar.TypeReg, Mode: 0o755}, app)
	add(&tar.Header{Name: "etc/passwd", Typeflag: tar.TypeReg, Mode: 0o644}, []byte("root:x:0:0::/:/bin/app\napp:x:1000:1000::/:/bin/app\n"))
	add(&tar.Header{Name: "etc/group", Typeflag: tar.TypeReg, Mode: 0o644}, []byte("root:x:0:\napp:x:1000:\n"))
	// The workload writes to its rootfs root, which belongs to the app user.
	add(&tar.Header{Name: "./", Typeflag: tar.TypeDir, Mode: 0o755, Uid: 1000, Gid: 1000}, nil)
	tw.Close()
	data := buf.Bytes()
	l, err := tarball.LayerFromOpener(func() (io.ReadCloser, error) { return io.NopCloser(bytes.NewReader(data)), nil })
	if err != nil {
		t.Fatal(err)
	}
	return l
}

func waitPhaseLong(t *testing.T, e *Executor, id string, phases ...instance.Phase) (st agent.ExecStatus) {
	t.Helper()
	deadline := time.Now().Add(60 * time.Second)
	for time.Now().Before(deadline) {
		st = status(e, id)
		for _, p := range phases {
			if st.Phase == p {
				return st
			}
		}
		time.Sleep(50 * time.Millisecond)
	}
	t.Fatalf("%s: timed out in phase %s (%s)", id, st.Phase, st.Reason)
	return st
}

func tailLogs(dir, id string) string {
	lines, _ := logbuf.ReadInstanceTail(filepath.Join(dir, "instances", id, "logs"), 200)
	return strings.Join(lines, "\n")
}

func hostUID(t *testing.T, pid int) string {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/status", pid))
	if err != nil {
		t.Fatal(err)
	}
	for _, l := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(l, "Uid:") {
			return strings.Fields(l)[1]
		}
	}
	return ""
}

func cgroupDir(t *testing.T, pid int) string {
	b, err := os.ReadFile(fmt.Sprintf("/proc/%d/cgroup", pid))
	if err != nil {
		t.Fatal(err)
	}
	// cgroup v2: "0::/path"
	_, p, _ := strings.Cut(strings.TrimSpace(string(b)), "::")
	return filepath.Join("/sys/fs/cgroup", p)
}

type smokeEnv struct {
	dir, host, digest string
	btrfs             bool
	rc                runtime.Runc
	vols              volume.Store
	e                 *Executor
	log               *syncBuf
	cache             image.Cache
	shift             *image.IDShift
	cfg               Config // e's config, for a second executor (agent restart)
	publish           func(t *testing.T, tag string, env ...string) string
}

// newSmokeEnv prepares a real-runc executor and an in-process registry
// holding smoke/app:1 (the smokeApp workload), or skips without
// KONTINER_RUNC_SMOKE=1.
func newSmokeEnv(t *testing.T) *smokeEnv {
	t.Helper()
	if os.Getenv("KONTINER_RUNC_SMOKE") != "1" {
		t.Skip("set KONTINER_RUNC_SMOKE=1 (as root, with runc) to run the real runc smoke tests")
	}
	if os.Geteuid() != 0 {
		t.Fatal("the runc smoke test needs root")
	}
	runcPath, err := exec.LookPath("runc")
	if err != nil {
		t.Fatal("runc not found in PATH")
	}
	base := os.Getenv("KONTINER_SMOKE_DIR")
	if base == "" {
		base = t.TempDir()
		os.Chmod(filepath.Dir(base), 0o711)
		os.Chmod(base, 0o711)
	} else if err := os.MkdirAll(base, 0o711); err != nil {
		t.Fatalf("KONTINER_SMOKE_DIR=%s: %v (point it at a directory on a mounted btrfs filesystem)", base, err)
	}
	dir, err := os.MkdirTemp(base, "smoke-")
	if err != nil {
		t.Fatal(err)
	}
	// As on a worker (see newExecutor): the user namespace's root must be
	// able to reach the rootfs and volumes.
	for _, d := range []string{dir, filepath.Join(dir, "instances"), filepath.Join(dir, "volumes")} {
		if err := os.MkdirAll(d, 0o711); err != nil {
			t.Fatal(err)
		}
		os.Chmod(d, 0o711)
	}
	for p := filepath.Dir(dir); p != "/"; p = filepath.Dir(p) {
		if fi, err := os.Stat(p); err == nil && fi.Mode().Perm()&0o001 == 0 {
			t.Fatalf("%s is not searchable by others; the user namespace's root cannot reach the rootfs (chmod o+x)", p)
		}
	}
	t.Cleanup(func() { os.RemoveAll(dir) })
	btrfs := onBtrfsFS(dir)
	if !btrfs && os.Getenv("KONTINER_SMOKE_ALLOW_NON_BTRFS") != "1" {
		t.Fatalf("%s is not on btrfs (set KONTINER_SMOKE_DIR to a btrfs path, or KONTINER_SMOKE_ALLOW_NON_BTRFS=1)", dir)
	}
	t.Logf("data dir %s (btrfs=%v), runc %s", dir, btrfs, runcPath)

	// Build the workload and publish it as an image.
	bin := buildSmokeApp(t)
	reg := httptest.NewTLSServer(ggcrregistry.New(ggcrregistry.Logger(log.New(io.Discard, "", 0))))
	t.Cleanup(reg.Close)
	host := strings.TrimPrefix(reg.URL, "https://")
	layer := smokeLayer(t, bin)
	img, _ := mutate.ConfigFile(empty.Image, &v1.ConfigFile{OS: "linux", Architecture: goruntime.GOARCH,
		Config: v1.Config{Entrypoint: []string{"/bin/app"}, User: "app"}})
	img, err = mutate.AppendLayers(img, layer)
	if err != nil {
		t.Fatal(err)
	}
	tag, _ := name.NewTag(host+"/smoke/app:1", name.Insecure)
	if err := remote.Write(tag, img, remote.WithTransport(reg.Client().Transport)); err != nil {
		t.Fatal(err)
	}
	h, _ := img.Digest()

	const base_ = 100000
	idmap := &runtime.IDMap{HostUID: base_, HostGID: base_, Size: 65536}
	registry := image.Registry{Transport: reg.Client().Transport, Shift: &image.IDShift{UID: base_, GID: base_, Size: 65536}}
	cache := image.NewCache(filepath.Join(dir, "images"))
	var sv volume.Subvolumer = volume.DirSubvolumer{}
	if btrfs {
		sv = volume.BtrfsSubvolumer{}
	}
	vols := volume.NewStore(filepath.Join(dir, "volumes"), sv)
	rc := runtime.Runc{Binary: runcPath, Root: filepath.Join(dir, "runc")}
	logw := &syncBuf{}
	cfg := Config{
		Dir: filepath.Join(dir, "instances"), Runtime: rc,
		Puller:   image.Puller{Resolver: registry, Fetcher: registry, Cache: cache},
		RootFS:   image.RootFS{Cache: cache, Snapshotter: image.CopySnapshotter{}},
		Platform: image.CurrentPlatform(), Volumes: &vols, Node: "smoke", UserNS: idmap,
		StopGrace: 5 * time.Second, ProbeInterval: 100 * time.Millisecond, Log: logw,
	}
	e := New(cfg)
	t.Cleanup(func() {
		if t.Failed() {
			t.Logf("executor log:\n%s", logw.String())
		}
	})
	// Leave nothing running: a stopped controller (standalone, bootstrap)
	// deliberately keeps its containers, so stop them here, then force-delete
	// whatever is still in this test's runc root. Runs before the directory
	// is removed (cleanups run last-registered first).
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		for _, st := range e.Instances() {
			if !st.Phase.Terminal() {
				_ = e.Stop(ctx, st.InstanceID)
			}
		}
		ids, _ := rc.List(ctx)
		for _, id := range ids {
			if err := rc.Delete(ctx, id, true); err != nil {
				t.Errorf("container %s left running: %v", id, err)
			}
		}
	})

	publish := func(t *testing.T, tag string, env ...string) string {
		t.Helper()
		img, _ := mutate.ConfigFile(empty.Image, &v1.ConfigFile{OS: "linux", Architecture: goruntime.GOARCH,
			Config: v1.Config{Entrypoint: []string{"/bin/app"}, User: "app", Env: env}})
		img, err := mutate.AppendLayers(img, layer)
		if err != nil {
			t.Fatal(err)
		}
		ref, _ := name.NewTag(host+"/smoke/app:"+tag, name.Insecure)
		if err := remote.Write(ref, img, remote.WithTransport(reg.Client().Transport)); err != nil {
			t.Fatal(err)
		}
		d, _ := img.Digest()
		return d.String()
	}
	return &smokeEnv{dir: dir, host: host, digest: h.String(), btrfs: btrfs, rc: rc, vols: vols, e: e, log: logw, cache: cache, shift: registry.Shift, cfg: cfg, publish: publish}
}
