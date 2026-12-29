package agent

import (
	"bytes"
	"context"
	"crypto/tls"
	"crypto/x509"
	"errors"
	"fmt"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/volume"
	"github.com/savana-id/kontiner/sdk"
)

// tarBtrfs stands in for the btrfs tool: a subvolume is a directory, a send
// stream is a tar. A file named fail-SUBCOMMAND next to it makes that fail;
// one named slow-send holds a stream open after its first bytes.
const tarBtrfs = `#!/bin/sh
dir=$(dirname "$0")
[ -e "$dir/fail-$1" ] && { [ "$1" = receive ] && cat >/dev/null; echo "ERROR: $1 failed" >&2; exit 1; }
case "$1 $2" in
"send -q") [ -e "$dir/slow-send" ] && { head -c 1000 /dev/zero; while [ -e "$dir/slow-send" ]; do sleep 0.05; done; }
  exec tar -C "$(dirname "$3")" -cf - "$(basename "$3")" ;;
"receive -e") tar -C "$3" -xf - || exit 1
  [ -e "$dir/corrupt" ] && find "$3" -type f | head -n 1 | while read -r f; do echo x >>"$f"; done; exit 0 ;;
"subvolume snapshot") [ "$3" = -r ] && exec cp -a "$4" "$5"; exec cp -a "$3" "$4" ;;
"subvolume delete") exec rm -rf "$3" ;;
"subvolume create") exec mkdir -p "$3" ;;
esac
exit 2
`

// writers sees every instance that has a volume, on all nodes.
type writers struct {
	t  *testing.T
	mu sync.Mutex
	by map[string]string // volume -> instance
}

func (w *writers) take(vol, id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if o := w.by[vol]; o != "" && o != id {
		w.t.Errorf("two writers of %s: %s and %s", vol, o, id)
	}
	w.by[vol] = id
}

func (w *writers) drop(vol, id string) {
	w.mu.Lock()
	defer w.mu.Unlock()
	if w.by[vol] == id {
		delete(w.by, vol)
	}
}

// volExec is a fakeExec that takes and checks volumes as the executor does.
type volExec struct {
	*fakeExec
	store volume.Store
	w     *writers
	fail  atomic.Bool // instances fail here
	vols  map[string][]string
}

func (e *volExec) Start(ctx context.Context, a master.Assignment) error {
	e.mu.Lock()
	_, known := e.inst[a.InstanceID]
	e.mu.Unlock()
	if known {
		return nil
	}
	_ = e.fakeExec.Start(ctx, a)
	bad := func(format string, args ...any) {
		e.mu.Lock()
		defer e.mu.Unlock()
		st := e.inst[a.InstanceID]
		st.Phase, st.Ready, st.Reason, st.VolumesUnmounted = instance.PhaseFailed, false, fmt.Sprintf(format, args...), true
	}
	for _, v := range a.Volumes {
		if err := e.store.Reserve(v, a.InstanceID); err != nil {
			bad("%v", err)
			return nil
		}
		meta, err := e.store.Get(v)
		if want, moved := a.VolumeGenerations[v]; err != nil || moved && meta.Generation != want {
			_ = e.store.Release(v, a.InstanceID)
			bad("volume %s: generation %d, want %d: %v", v, meta.Generation, want, err)
			return nil
		}
		e.w.take(v, a.InstanceID)
		f, err := os.OpenFile(filepath.Join(e.store.Path(v), "runs"), os.O_CREATE|os.O_APPEND|os.O_WRONLY, 0o600)
		if err != nil {
			return err
		}
		fmt.Fprintln(f, a.InstanceID)
		f.Close()
	}
	e.mu.Lock()
	e.vols[a.InstanceID] = a.Volumes
	e.mu.Unlock()
	if e.fail.Load() {
		e.release(a.InstanceID)
		bad("exit code 3")
	}
	return nil
}

func (e *volExec) release(id string) {
	e.mu.Lock()
	vols := e.vols[id]
	delete(e.vols, id)
	e.mu.Unlock()
	for _, v := range vols {
		e.w.drop(v, id)
		_ = e.store.Release(v, id)
	}
}

func (e *volExec) Stop(ctx context.Context, id string) error {
	e.release(id)
	return e.fakeExec.Stop(ctx, id)
}

type moveNode struct {
	name  string
	s     *Syncer
	ex    *volExec
	store volume.Store
	bin   string // directory of its btrfs
	log   *syncBuffer
}

func (n *moveNode) flag(name string, on bool) {
	p := filepath.Join(n.bin, name)
	if on {
		_ = os.WriteFile(p, nil, 0o600)
	} else {
		_ = os.Remove(p)
	}
}

type moveLab struct {
	*lab
	a, b *moveNode
	c    *sdk.Client
	inst string // the instance on a
	cut  atomic.Int32
	down atomic.Pointer[string] // a node whose agent does nothing
}

func db(vols ...string) string {
	members, mounts := "", ""
	for _, v := range vols {
		members += ", {kind: Volume, name: " + v + "}"
		mounts += "{name: " + v + ", mountPath: /" + v + "},"
	}
	return `apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: db}
spec: {members: [{kind: Workload, name: db}` + members + `]}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: db}
spec:
  image: registry.lab.example/db:1
  replicas: 1
  resources: {requests: {cpu: 100m, memory: 64Mi}}
  volumes: [` + mounts + `]
`
}

// cutBody ends a request in the middle.
type cutBody struct {
	io.ReadCloser
	left int
}

func (c *cutBody) Read(p []byte) (int, error) {
	if c.left <= 0 {
		return 0, errors.New("connection reset")
	}
	n, err := c.ReadCloser.Read(p[:min(len(p), c.left)])
	c.left -= n
	return n, err
}

func newMoveLab(t *testing.T, vols ...string) *moveLab {
	t.Helper()
	ml := &moveLab{}
	ml.lab = newLabWith(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/data") && ml.cut.Add(-1) >= 0 {
				r.Body = &cutBody{r.Body, 5000}
			}
			h.ServeHTTP(w, r)
		})
	})
	w := &writers{t: t, by: map[string]string{}}
	node := func(name string) *moveNode {
		dir, bin := t.TempDir(), t.TempDir()
		if err := os.WriteFile(filepath.Join(bin, "btrfs"), []byte(tarBtrfs), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := ml.join(name, dir, nil); err != nil {
			t.Fatal(err)
		}
		sv := volume.BtrfsSubvolumer{Binary: filepath.Join(bin, "btrfs")}
		if err := os.MkdirAll(filepath.Join(dir, "volumes"), 0o700); err != nil {
			t.Fatal(err)
		}
		st := volume.NewStore(filepath.Join(dir, "volumes"), sv)
		n := &moveNode{name: name, store: st, bin: bin, log: &syncBuffer{}, ex: &volExec{fakeExec: newFakeExec(), store: st, w: w, vols: map[string][]string{}}}
		n.s = syncerFor(t, dir, n.ex, &bytes.Buffer{})
		snap := volume.BtrfsSnapshotter{BtrfsSubvolumer: sv}
		n.s.Log = n.log
		n.s.Moves = &MoveCleanup{Store: &n.store, Snap: snap, Node: name}
		n.s.Volumes = &LocalVolumes{Store: st, Node: name}
		n.s.Mover = &Mover{Store: st, Snap: snap, Stream: volume.BtrfsStream{Binary: sv.Binary}, Node: name, API: n.s.API.(MoveAPI), Log: n.log}
		return n
	}
	ml.a, ml.b = node("a"), node("b")
	for i, v := range vols {
		if _, _, err := ml.m.CreateVolume(v, "a", "test", time.Now()); err != nil {
			t.Fatal(err)
		}
		if _, err := ml.a.store.Create(context.Background(), v, "a"); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(ml.a.store.Path(v), "data"), bytes.Repeat([]byte{byte('A' + i)}, 300_000), 0o640); err != nil {
			t.Fatal(err)
		}
	}
	if len(vols) == 0 { // so that it starts on a
		if err := ml.a.s.Sync(context.Background()); err != nil {
			t.Fatal(err)
		}
	}
	b, err := manifest.Parse(strings.NewReader(db(vols...)))
	if err != nil {
		t.Fatal(err)
	}
	if len(vols) > 0 {
		ml.turn()
	}
	res, err := ml.m.ApplyBox(b, "", "test")
	if err != nil {
		t.Fatal(err)
	}
	if len(vols) == 0 {
		if err := ml.m.Reconcile(time.Now()); err != nil {
			t.Fatal(err)
		}
	}
	if phase := ml.converge(res.Operation.ID, ml.a.s, ml.b.s); phase != "Succeeded" {
		t.Fatal(phase)
	}
	ml.c = ml.client(ca.RoleOperator)
	ins, err := ml.c.ListInstances(context.Background())
	if err != nil || len(ins) != 1 || ins[0].Node != "a" {
		t.Fatalf("%+v %v", ins, err)
	}
	ml.inst = ins[0].ID
	return ml
}

func (l *moveLab) client(role string) *sdk.Client {
	l.t.Helper()
	certPEM, keyPEM, err := l.m.CA.IssueClient("ops", role)
	if err != nil {
		l.t.Fatal(err)
	}
	cert, err := tls.X509KeyPair(certPEM, keyPEM)
	if err != nil {
		l.t.Fatal(err)
	}
	pool := x509.NewCertPool()
	pool.AddCert(l.m.CA.Cert)
	c, err := sdk.New(sdk.Config{Server: l.srv.URL, TLSConfig: &tls.Config{RootCAs: pool, Certificates: []tls.Certificate{cert}, MinVersion: tls.VersionTLS13}})
	if err != nil {
		l.t.Fatal(err)
	}
	return c
}

// turn is one sync of both workers and one pass of the master.
func (l *moveLab) turn() {
	l.t.Helper()
	for _, n := range []*moveNode{l.a, l.b} {
		if d := l.down.Load(); d == nil || *d != n.name {
			_ = n.s.Sync(context.Background())
		}
	}
	if err := l.m.Reconcile(time.Now()); err != nil {
		l.t.Fatal(err)
	}
}

func (l *moveLab) start() string {
	l.t.Helper()
	r, err := l.c.MigrateInstance(context.Background(), l.inst, "b", sdk.ActionOptions{})
	if err != nil {
		l.t.Fatal(err)
	}
	return r.OperationID
}

// until runs the cluster until ok, for the migration of op.
func (l *moveLab) until(op string, ok func(*sdk.Migration) bool) *sdk.Migration {
	l.t.Helper()
	var mg *sdk.Migration
	for end := time.Now().Add(40 * time.Second); time.Now().Before(end); time.Sleep(20 * time.Millisecond) {
		l.turn()
		var err error
		if mg, err = l.c.GetMigration(context.Background(), op); err != nil {
			l.t.Fatal(err)
		}
		if ok(mg) {
			return mg
		}
	}
	l.t.Fatalf("still %+v\na: %s\nb: %s", mg, l.a.log, l.b.log)
	return nil
}

func ended(m *sdk.Migration) bool { return sdk.Terminal(m.Phase) }

// check looks at the cluster after a migration: one instance, on node, with
// the data of every volume there and nowhere else.
func (l *moveLab) check(on, off *moveNode, runs int, vols ...string) string {
	l.t.Helper()
	for range 6 { // clean up
		l.turn()
		time.Sleep(20 * time.Millisecond)
	}
	ins, err := l.c.ListInstances(context.Background())
	if err != nil || len(ins) != 1 || ins[0].Node != on.name || !ins[0].Ready || on.ex.running() != 1 || off.ex.running() != 0 {
		l.t.Fatalf("instances %+v %v\na: %s\nb: %s", ins, err, l.a.log, l.b.log)
	}
	for i, v := range vols {
		data, err := os.ReadFile(filepath.Join(on.store.Path(v), "data"))
		if err != nil || !bytes.Equal(data, bytes.Repeat([]byte{byte('A' + i)}, 300_000)) {
			l.t.Errorf("volume %s on %s: %d bytes, %v", v, on.name, len(data), err)
		}
		who, _ := os.ReadFile(filepath.Join(on.store.Path(v), "runs"))
		if got := strings.Fields(string(who)); len(got) != runs || got[len(got)-1] != ins[0].ID {
			l.t.Errorf("volume %s was written by %v, now %s", v, got, ins[0].ID)
		}
		if _, err := os.Stat(filepath.Join(off.store.Path(v), "..")); !os.IsNotExist(err) {
			l.t.Errorf("volume %s is left on %s: %v\n%s", v, off.name, err, off.log)
		}
		ents, _ := os.ReadDir(filepath.Join(on.store.Path(v), ".."))
		for _, e := range ents {
			if strings.HasPrefix(e.Name(), "staging") || strings.HasPrefix(e.Name(), "snap") {
				l.t.Errorf("left on %s: %s", on.name, e.Name())
			}
		}
		if req, err := l.m.NodeVolumeRequests(on.name); err != nil || !slices.Contains(req, v) {
			l.t.Errorf("volume %s is not requested on %s: %v %v", v, on.name, req, err)
		}
	}
	return ins[0].ID
}

func TestMigrateWithoutVolumes(t *testing.T) {
	l := newMoveLab(t)
	ctx := context.Background()
	p, err := l.c.MigrationTargets(ctx, l.inst)
	if err != nil || p.Blocked != "" || p.Downtime || len(p.Volumes) != 0 || len(p.Targets) != 1 || p.Targets[0] != (sdk.MigrationTarget{Node: "b"}) {
		t.Fatalf("%+v %v", p, err)
	}
	op := l.start()
	mg := l.until(op, func(m *sdk.Migration) bool {
		if n := l.a.ex.running() + l.b.ex.running(); n < 1 {
			t.Error("no instance runs")
		}
		return ended(m)
	})
	if mg.Phase != sdk.PhaseSucceeded || mg.Stage != sdk.MigrationDone {
		t.Fatalf("%+v", mg)
	}
	if id := l.check(l.b, l.a, 0); id != mg.NewInstance {
		t.Errorf("runs %s, not %s", id, mg.NewInstance)
	}
}

func TestMigrateWithoutVolumesFails(t *testing.T) {
	l := newMoveLab(t)
	l.b.ex.fail.Store(true)
	mg := l.until(l.start(), ended)
	if mg.Phase != sdk.PhaseFailed || !strings.Contains(mg.Reason, "exit code 3") || !strings.Contains(mg.Reason, "still runs on a") {
		t.Fatalf("%+v", mg)
	}
	if id := l.check(l.a, l.b, 0); id != l.inst {
		t.Errorf("%s runs, not the one from before", id)
	}
}

func TestMigrateVolumes(t *testing.T) {
	l := newMoveLab(t, "data", "wal")
	ctx := context.Background()
	p, err := l.c.MigrationTargets(ctx, l.inst)
	if err != nil || !p.Downtime || len(p.Volumes) != 2 || p.Volumes[1].Name != "wal" || p.Targets[0].Reason != "" {
		t.Fatalf("%+v %v", p, err)
	}
	r, err := l.c.MigrateInstance(ctx, l.inst, "b", sdk.ActionOptions{IdempotencyKey: "once"})
	if err != nil {
		t.Fatal(err)
	}
	mg := l.until(r.OperationID, ended)
	if mg.Phase != sdk.PhaseSucceeded || mg.Attempt != 1 || !mg.Volumes[0].Verified || !mg.Volumes[1].Verified || mg.Volumes[1].SentBytes < 300_000 || mg.Volumes[1].SizeBytes < 300_000 {
		t.Fatalf("%+v", mg)
	}
	if id := l.check(l.b, l.a, 2, "data", "wal"); id != mg.NewInstance {
		t.Errorf("runs %s, not %s", id, mg.NewInstance)
	}
	// The same request again is the same migration, though the instance is gone.
	if again, err := l.c.MigrateInstance(ctx, l.inst, "b", sdk.ActionOptions{IdempotencyKey: "once"}); err != nil || again.OperationID != r.OperationID {
		t.Errorf("%+v %v", again, err)
	}
	if _, err := l.c.MigrateInstance(ctx, l.inst, "a", sdk.ActionOptions{IdempotencyKey: "once"}); !errors.Is(err, sdk.ErrConflict) {
		t.Errorf("one key for two targets: %v", err)
	}
	// And back.
	r, err = l.c.MigrateInstance(ctx, mg.NewInstance, "a", sdk.ActionOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if mg = l.until(r.OperationID, ended); mg.Phase != sdk.PhaseSucceeded {
		t.Fatalf("%+v", mg)
	}
	l.check(l.a, l.b, 3, "data", "wal")
}

// A failure before the new instance is ready leaves the instance running on
// the source, with its data; another migration then works.
func TestMigrationGoesBack(t *testing.T) {
	for what, c := range map[string]struct {
		breaks, mends func(l *moveLab)
		reason        string
	}{
		"send":     {func(l *moveLab) { l.a.flag("fail-send", true) }, func(l *moveLab) { l.a.flag("fail-send", false) }, "wal|data"},
		"receive":  {func(l *moveLab) { l.b.flag("fail-receive", true) }, func(l *moveLab) { l.b.flag("fail-receive", false) }, "receive"},
		"corrupt":  {func(l *moveLab) { l.b.flag("corrupt", true) }, func(l *moveLab) { l.b.flag("corrupt", false) }, "differs from the source"},
		"startup":  {func(l *moveLab) { l.b.ex.fail.Store(true) }, func(l *moveLab) { l.b.ex.fail.Store(false) }, "exit code 3"},
		"cut":      {func(l *moveLab) { l.cut.Store(99) }, func(l *moveLab) { l.cut.Store(0) }, "volume"},
		"occupied": {func(l *moveLab) { os.MkdirAll(filepath.Join(l.b.store.Path("wal"), ".."), 0o700) }, func(l *moveLab) { os.RemoveAll(filepath.Join(l.b.store.Path("wal"), "..")) }, "wal"},
	} {
		t.Run(what, func(t *testing.T) {
			t.Parallel()
			l := newMoveLab(t, "data", "wal")
			c.breaks(l)
			mg := l.until(l.start(), ended)
			ok := false
			for _, r := range strings.Split(c.reason, "|") {
				ok = ok || strings.Contains(mg.Reason, r)
			}
			if mg.Phase != sdk.PhaseFailed || !ok {
				t.Fatalf("%+v", mg)
			}
			c.mends(l)
			runs := 2
			if what == "occupied" { // found before anything stopped
				runs = 1
			}
			l.inst = l.check(l.a, l.b, runs, "data", "wal")
			if mg = l.until(l.start(), ended); mg.Phase != sdk.PhaseSucceeded {
				t.Fatalf("again: %+v", mg)
			}
			l.check(l.b, l.a, runs+1, "data", "wal")
		})
	}
}

// A transfer that is cut once is repeated, and the migration succeeds.
func TestMigrationRetriesTransfer(t *testing.T) {
	l := newMoveLab(t, "data")
	l.cut.Store(1)
	mg := l.until(l.start(), ended)
	if mg.Phase != sdk.PhaseSucceeded || mg.Attempt != 2 {
		t.Fatalf("%+v", mg)
	}
	l.check(l.b, l.a, 2, "data")
}

func TestAbortMigration(t *testing.T) {
	l := newMoveLab(t, "data", "wal")
	l.a.flag("slow-send", true)
	op := l.start()
	l.until(op, func(m *sdk.Migration) bool { return m.Stage == sdk.MigrationCopy && m.Volumes[0].SentBytes > 0 })
	if _, err := l.c.PatchWorkload(context.Background(), "db", "db", map[string]any{"image": "registry.lab.example/db:2"}, sdk.PatchOptions{}); !errors.Is(err, sdk.ErrConflict) {
		t.Errorf("the Box changed during a migration: %v", err)
	}
	if _, err := l.c.DeleteInstance(context.Background(), l.inst, sdk.ActionOptions{}); err == nil {
		t.Error("the instance was replaced during a migration")
	}
	if _, err := l.c.AbortOperation(context.Background(), op, "changed my mind"); err != nil {
		t.Fatal(err)
	}
	mg := l.until(op, ended)
	if mg.Phase != sdk.PhaseAborted || !strings.Contains(mg.Reason, "changed my mind") || !strings.Contains(mg.Reason, "runs on a again") {
		t.Fatalf("%+v", mg)
	}
	l.a.flag("slow-send", false)
	l.check(l.a, l.b, 2, "data", "wal")
}

// Agents that restart at any point do their steps again.
func TestMigrationSurvivesAgentRestarts(t *testing.T) {
	l := newMoveLab(t, "data")
	seen := map[string]bool{}
	mg := l.until(l.start(), func(m *sdk.Migration) bool {
		if !seen[m.Stage] && !ended(m) {
			seen[m.Stage] = true
			for _, n := range []*moveNode{l.a, l.b} {
				old := n.s.Mover
				old.Update(context.Background(), 0, nil) // as when the process ends
				for old.busy(m.Operation) {
					time.Sleep(time.Millisecond)
				}
				n.s.Mover = &Mover{Store: old.Store, Snap: old.Snap, Stream: old.Stream, Node: old.Node, API: old.API, Log: old.Log}
			}
		}
		return ended(m)
	})
	if mg.Phase != sdk.PhaseSucceeded || !seen[sdk.MigrationCopy] {
		t.Fatalf("%+v %v", mg, seen)
	}
	l.check(l.b, l.a, 2, "data")
}

// The target disappears while it receives: the instance returns to the source.
func TestMigrationTargetLost(t *testing.T) {
	old := master.MigrationPatience
	master.MigrationPatience = 700 * time.Millisecond
	t.Cleanup(func() { master.MigrationPatience = old })
	l := newMoveLab(t, "data")
	op := l.start()
	l.until(op, func(m *sdk.Migration) bool { return m.Stage == sdk.MigrationCopy })
	b := "b"
	l.b.s.Mover.Update(context.Background(), 0, nil)
	l.down.Store(&b)
	mg := l.until(op, ended)
	if mg.Phase != sdk.PhaseFailed || !strings.Contains(mg.Reason, "runs on a again") {
		t.Fatalf("%+v", mg)
	}
	l.down.Store(nil) // it comes back
	l.check(l.a, l.b, 2, "data")
}

func TestMigrationRefused(t *testing.T) {
	l := newMoveLab(t, "data")
	ctx := context.Background()
	refused := func(why, node string) {
		t.Helper()
		if _, err := l.c.MigrateInstance(ctx, l.inst, node, sdk.ActionOptions{}); !errors.Is(err, sdk.ErrConflict) || !strings.Contains(err.Error(), why) {
			t.Errorf("%s: %v", why, err)
		}
	}
	refused("the instance is there", "a")
	refused("no node ghost", "ghost")
	if _, err := l.c.MigrateInstance(ctx, "ghost", "b", sdk.ActionOptions{}); !errors.Is(err, sdk.ErrNotFound) || errors.Is(err, sdk.ErrIncompatible) {
		t.Errorf("no such instance: %v", err)
	}
	if _, err := l.c.GetMigration(ctx, "ghost"); !errors.Is(err, sdk.ErrNotFound) {
		t.Errorf("no such migration: %v", err)
	}
	if _, err := l.m.CordonNode("b"); err != nil {
		t.Fatal(err)
	}
	refused("b: ", "b")
	if p, err := l.c.MigrationTargets(ctx, l.inst); err != nil || p.Targets[0].Reason == "" {
		t.Errorf("a cordoned target: %+v %v", p, err)
	}
	if _, err := l.m.UncordonNode("b"); err != nil {
		t.Fatal(err)
	}
	mover := l.b.s.Mover
	l.b.s.Mover = nil
	l.turn()
	refused("cannot receive volumes", "b")
	l.b.s.Mover = mover
	if _, err := l.b.store.Create(ctx, "data", "b"); err != nil {
		t.Fatal(err)
	}
	l.turn()
	refused("b has a volume data too", "b")
	_ = l.b.store.Delete(ctx, "data")
	l.turn()
	dep := l.client(ca.RoleDeployer)
	if _, err := dep.MigrateInstance(ctx, l.inst, "b", sdk.ActionOptions{}); !errors.Is(err, sdk.ErrForbidden) {
		t.Errorf("a deployer: %v", err)
	}
	if _, err := dep.MigrationTargets(ctx, l.inst); !errors.Is(err, sdk.ErrForbidden) {
		t.Errorf("a deployer: %v", err)
	}
	// Nothing changed, and a worker cannot take part in what it is not told.
	if id := l.check(l.a, l.b, 1, "data"); id != l.inst {
		t.Errorf("the instance was replaced by %s", id)
	}
	if err := l.b.s.Mover.API.SendVolume(ctx, "op", "data", 1, strings.NewReader("x")); err == nil {
		t.Error("a worker sent a volume of no move")
	}
	if _, err := l.b.s.Mover.API.ReceiveVolume(ctx, "op", "data", 1); err == nil {
		t.Error("a worker received a volume of no move")
	}
}
