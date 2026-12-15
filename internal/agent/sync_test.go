package agent

import (
	"bytes"
	"context"
	"github.com/savana-id/kontiner/internal/worker"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/version"
)

const box = `apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: web}
spec: {members: [{kind: Workload, name: web}]}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: web}
spec:
  image: registry.lab.example/web:TAG
  replicas: 2
  resources: {requests: {cpu: 100m, memory: 64Mi}}
`

// fakeExec runs nothing: instances become Ready (or Failed for :bad) at once.
type fakeExec struct {
	mu      sync.Mutex
	inst    map[string]*ExecStatus
	started []string
}

func newFakeExec() *fakeExec { return &fakeExec{inst: map[string]*ExecStatus{}} }

func (f *fakeExec) Start(_ context.Context, a master.Assignment) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if _, ok := f.inst[a.InstanceID]; ok {
		return nil
	}
	f.started = append(f.started, a.InstanceID)
	st := &ExecStatus{InstanceID: a.InstanceID, Phase: instance.PhaseReady, Ready: true}
	if strings.HasSuffix(a.Image, ":bad") {
		st.Phase, st.Ready, st.Reason = instance.PhaseFailed, false, "exit code 1"
	}
	f.inst[a.InstanceID] = st
	return nil
}

func (f *fakeExec) Stop(_ context.Context, id string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if st, ok := f.inst[id]; ok {
		st.Ready, st.VolumesUnmounted = false, true
		if st.Phase != instance.PhaseFailed {
			st.Phase = instance.PhaseStopped
		}
	}
	return nil
}

func (f *fakeExec) Forget(id string) { f.mu.Lock(); delete(f.inst, id); f.mu.Unlock() }

func (f *fakeExec) Instances() []ExecStatus {
	f.mu.Lock()
	defer f.mu.Unlock()
	var out []ExecStatus
	for _, st := range f.inst {
		out = append(out, *st)
	}
	return out
}

func (f *fakeExec) running() int {
	n := 0
	for _, st := range f.Instances() {
		if !st.Phase.Terminal() {
			n++
		}
	}
	return n
}

type lab struct {
	t   *testing.T
	m   *master.Master
	srv *httptest.Server
}

func newLab(t *testing.T) *lab { return newLabWith(t, nil) }

// newLabWith wraps the API handler, e.g. to drop a response.
func newLabWith(t *testing.T, wrap func(http.Handler) http.Handler) *lab {
	t.Helper()
	m, err := master.Bootstrap(t.TempDir())
	t.Cleanup(func() { m.Close() })
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { m.Close() })
	certPEM, keyPEM, err := m.CA.IssueServer("kontiner-api", []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := api.TLSConfig(m.CA, certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	h, err := (&api.Server{M: m}).Handler()
	if err != nil {
		t.Fatal(err)
	}
	if wrap != nil {
		h = wrap(h)
	}
	srv := httptest.NewUnstartedServer(h)
	srv.TLS = cfg
	srv.StartTLS()
	t.Cleanup(srv.Close)
	return &lab{t: t, m: m, srv: srv}
}

func (l *lab) join(name, dataDir string, mod func(*JoinOptions)) error {
	l.t.Helper()
	tok, err := l.m.IssueEnrollmentToken(time.Hour)
	if err != nil {
		l.t.Fatal(err)
	}
	o := JoinOptions{
		Server: l.srv.URL, Token: tok, NodeName: name, CAFinger: ca.Fingerprint(l.m.CA.Cert),
		Arch: "amd64", Version: version.Version, DataDir: dataDir,
		Allocatable: cluster.Resources{CPUMillis: 2000, MemBytes: 4 << 30},
	}
	if mod != nil {
		mod(&o)
	}
	return Join(context.Background(), o)
}

func (l *lab) apply(tag string) string {
	l.t.Helper()
	b, err := manifest.Parse(strings.NewReader(strings.Replace(box, "TAG", tag, 1)))
	if err != nil {
		l.t.Fatal(err)
	}
	res, err := l.m.ApplyBox(b, "", "test")
	if err != nil {
		l.t.Fatal(err)
	}
	return res.Operation.ID
}

// converge runs reconcile and worker syncs until the operation is terminal.
func (l *lab) converge(op string, syncers ...*Syncer) string {
	l.t.Helper()
	for i := 0; i < 40; i++ {
		// Agents sync (and so heartbeat) as soon as they start.
		for _, s := range syncers {
			_ = s.Sync(context.Background())
		}
		if err := l.m.Reconcile(time.Now()); err != nil {
			l.t.Fatal(err)
		}
		o, err := l.m.Operations.Get(op)
		if err != nil {
			l.t.Fatal(err)
		}
		if o.Phase.Terminal() {
			return string(o.Phase)
		}
	}
	l.t.Fatalf("operation %s did not finish", op)
	return ""
}

func syncerFor(t *testing.T, dataDir string, ex Executor, log *bytes.Buffer) *Syncer {
	t.Helper()
	m, err := ConnectMaster(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	return &Syncer{API: m, Exec: ex, Version: version.Version, Address: "10.0.0.1",
		Disk: func() (int64, bool) { return 50 << 30, false }, Log: log}
}

func TestJoinAndRunAssignments(t *testing.T) {
	l := newLab(t)
	dirs := []string{t.TempDir(), t.TempDir()}
	var log bytes.Buffer
	var syncers []*Syncer
	var execs []*fakeExec
	for i, name := range []string{"w1", "w2"} {
		if err := l.join(name, dirs[i], nil); err != nil {
			t.Fatalf("join %s: %v", name, err)
		}
		ex := newFakeExec()
		execs = append(execs, ex)
		syncers = append(syncers, syncerFor(t, dirs[i], ex, &log))
	}
	if info, _ := os.Stat(clusterPath(dirs[0])); info.Mode().Perm() != 0o600 {
		t.Errorf("cluster.json mode %v", info.Mode().Perm())
	}
	// The nodes appear with their version and address after the first sync.
	for _, s := range syncers {
		if err := s.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	n, err := l.m.Nodes.Get("w1")
	if err != nil || n.AgentVersion != version.Version || n.Address != "10.0.0.1" || n.LastHeartbeat.IsZero() {
		t.Fatalf("node w1 = %+v, %v", n, err)
	}

	if phase := l.converge(l.apply("1.0"), syncers...); phase != "Succeeded" {
		t.Fatalf("apply 1.0 = %s", phase)
	}
	if got := execs[0].running() + execs[1].running(); got != 2 {
		t.Errorf("running instances = %d, want 2", got)
	}
	// A rolling update replaces both instances; old ones are stopped and,
	// once the master drops them, forgotten.
	if phase := l.converge(l.apply("2.0"), syncers...); phase != "Succeeded" {
		t.Fatalf("apply 2.0 = %s", phase)
	}
	for i := 0; i < 5; i++ {
		_ = l.m.Reconcile(time.Now())
		for _, s := range syncers {
			_ = s.Sync(context.Background())
		}
	}
	if got := execs[0].running() + execs[1].running(); got != 2 {
		t.Errorf("running after update = %d, want 2", got)
	}
	if started := len(execs[0].started) + len(execs[1].started); started != 4 {
		t.Errorf("instances started = %d, want 4", started)
	}
	// A failing image fails the rollout and restores the last good revision.
	if phase := l.converge(l.apply("bad"), syncers...); phase != "Failed" {
		t.Fatalf("apply bad = %s", phase)
	}
	for i := 0; i < 10; i++ {
		_ = l.m.Reconcile(time.Now())
		for _, s := range syncers {
			_ = s.Sync(context.Background())
		}
	}
	if got := execs[0].running() + execs[1].running(); got != 2 {
		t.Errorf("running after failed rollout = %d, want 2", got)
	}
}

func TestFencedNodeStopsEverything(t *testing.T) {
	l := newLab(t)
	dir := t.TempDir()
	if err := l.join("w1", dir, nil); err != nil {
		t.Fatal(err)
	}
	ex := newFakeExec()
	var log bytes.Buffer
	s := syncerFor(t, dir, ex, &log)
	if phase := l.converge(l.apply("1.0"), s); phase != "Succeeded" {
		t.Fatalf("apply = %s", phase)
	}
	if ex.running() != 2 {
		t.Fatalf("running = %d", ex.running())
	}
	if _, err := l.m.Nodes.Fence("w1", nil, nil, time.Now()); err != nil {
		t.Fatal(err)
	}
	err := s.Sync(context.Background())
	if err == nil || !strings.Contains(err.Error(), "fenced") {
		t.Fatalf("sync after fence = %v", err)
	}
	if ex.running() != 0 {
		t.Errorf("instances still running on a fenced node: %d", ex.running())
	}
	if !strings.Contains(log.String(), "fenced by the master") {
		t.Errorf("log = %q", log.String())
	}
}

// Instances the master does not list (left over from before a restart, or
// removed) are stopped, and forgotten once stopped.
func TestUnlistedInstancesAreStopped(t *testing.T) {
	l := newLab(t)
	dir := t.TempDir()
	if err := l.join("w1", dir, nil); err != nil {
		t.Fatal(err)
	}
	ex := newFakeExec()
	ex.inst["ghost"] = &ExecStatus{InstanceID: "ghost", Phase: instance.PhaseReady, Ready: true}
	var log bytes.Buffer
	s := syncerFor(t, dir, ex, &log)
	_ = s.Sync(context.Background())
	if st := ex.inst["ghost"]; st == nil || st.Phase != instance.PhaseStopped {
		t.Fatalf("ghost = %+v", st)
	}
	_ = s.Sync(context.Background())
	if _, ok := ex.inst["ghost"]; ok {
		t.Error("stopped unlisted instance not forgotten")
	}
}

func TestJoinTrust(t *testing.T) {
	l := newLab(t)
	other, err := ca.Generate("other")
	if err != nil {
		t.Fatal(err)
	}
	otherPEM := other.CertPEM()
	cases := []struct {
		name string
		mod  func(*JoinOptions)
		want string
	}{
		{"wrong fingerprint", func(o *JoinOptions) { o.CAFinger = ca.Fingerprint(other.Cert) }, "did not present the cluster CA"},
		{"wrong CA file", func(o *JoinOptions) { o.CAFinger, o.CAPEM = "", otherPEM }, "certificate"},
		{"both", func(o *JoinOptions) { o.CAPEM = otherPEM }, "exactly one"},
		{"neither", func(o *JoinOptions) { o.CAFinger = "" }, "exactly one"},
		{"http", func(o *JoinOptions) { o.Server = strings.Replace(o.Server, "https", "http", 1) }, "https://"},
		{"bad token", func(o *JoinOptions) { o.Token = "nope" }, "master:"},
	}
	for _, c := range cases {
		dir := t.TempDir()
		err := l.join("w1", dir, c.mod)
		if err == nil || !strings.Contains(err.Error(), c.want) {
			t.Errorf("%s: err = %v, want %q", c.name, err, c.want)
		}
		if _, err := LoadCluster(dir); err == nil {
			t.Errorf("%s: cluster.json written", c.name)
		}
	}
	// Joining with the CA file works too, and a second join is refused.
	dir := t.TempDir()
	if err := l.join("w2", dir, func(o *JoinOptions) { o.CAFinger, o.CAPEM = "", l.m.CA.CertPEM() }); err != nil {
		t.Fatalf("join with CA file: %v", err)
	}
	if err := l.join("w2", dir, nil); err == nil || !strings.Contains(err.Error(), "already joined") {
		t.Errorf("second join = %v", err)
	}
}

// The master registers the node but the response is lost: re-running the
// join with the same token completes it with the key saved before the first
// attempt.
func TestJoinRetryAfterLostResponse(t *testing.T) {
	var dropped atomic.Bool
	l := newLabWith(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.URL.Path == "/api/v1/enroll" && dropped.CompareAndSwap(false, true) {
				h.ServeHTTP(httptest.NewRecorder(), r) // processed...
				panic(http.ErrAbortHandler)            // ...but the answer never arrives
			}
			h.ServeHTTP(w, r)
		})
	})
	tok, err := l.m.IssueEnrollmentToken(time.Hour)
	if err != nil {
		t.Fatal(err)
	}
	dir := t.TempDir()
	o := JoinOptions{Server: l.srv.URL, Token: tok, NodeName: "w1", CAFinger: ca.Fingerprint(l.m.CA.Cert),
		Arch: "amd64", Version: version.Version, DataDir: dir, Allocatable: cluster.Resources{CPUMillis: 1000, MemBytes: 1 << 30}}
	if err := Join(context.Background(), o); err == nil {
		t.Fatal("first join succeeded although its response was dropped")
	}
	if _, err := l.m.Nodes.Get("w1"); err != nil {
		t.Fatalf("node not registered by the first attempt: %v", err)
	}
	pending, err := os.ReadFile(pendingPath(dir, "w1"))
	if err != nil {
		t.Fatalf("pending key not kept: %v", err)
	}
	if err := Join(context.Background(), o); err != nil {
		t.Fatalf("retry: %v", err)
	}
	key, _, _, err := worker.LoadIdentity(dir)
	if err != nil || !bytes.Equal(key, pending) {
		t.Errorf("identity key differs from the pending key (%v)", err)
	}
	if _, err := os.Stat(pendingPath(dir, "w1")); !os.IsNotExist(err) {
		t.Errorf("pending key left after join: %v", err)
	}
	s := syncerFor(t, dir, newFakeExec(), &bytes.Buffer{})
	if err := s.Sync(context.Background()); err != nil {
		t.Fatalf("sync with the resumed identity: %v", err)
	}
	// After the first report, the token is spent for good.
	if err := Join(context.Background(), JoinOptions{Server: o.Server, Token: tok, NodeName: "w1", CAFinger: o.CAFinger,
		Arch: "amd64", Version: version.Version, DataDir: t.TempDir(), Allocatable: o.Allocatable}); err == nil {
		t.Error("token reused after the node reported")
	}
}
