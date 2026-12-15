package agent

import (
	"bytes"
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/master"
)

// swapHandler lets a test replace the master behind one TLS endpoint, as an
// operator restarts the master after a restore.
type swapHandler struct{ h atomic.Pointer[http.Handler] }

func (s *swapHandler) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	(*s.h.Load()).ServeHTTP(w, r)
}

func (s *swapHandler) set(t *testing.T, m *master.Master) {
	h, err := (&api.Server{M: m}).Handler()
	if err != nil {
		t.Fatal(err)
	}
	s.h.Store(&h)
}

func listedIDs(t *testing.T, m *master.Master, node string) []string {
	t.Helper()
	items, err := m.NodeAssignments(node)
	if err != nil {
		t.Fatal(err)
	}
	var ids []string
	for _, a := range items {
		if !a.Stop {
			ids = append(ids, a.InstanceID)
		}
	}
	sort.Strings(ids)
	return ids
}

func (f *fakeExec) runningIDs() []string {
	var ids []string
	for _, st := range f.Instances() {
		if !st.Phase.Terminal() {
			ids = append(ids, st.InstanceID)
		}
	}
	sort.Strings(ids)
	return ids
}

// After the master's state is restored from a backup, reports made under
// the old control-plane epoch are refused, and the worker resyncs: it runs
// what the restored state assigns and stops what was assigned after the
// backup.
func TestWorkerResyncsAfterRestore(t *testing.T) {
	dataDir := t.TempDir()
	m1, err := master.Bootstrap(dataDir)
	t.Cleanup(func() { m1.Close() })
	if err != nil {
		t.Fatal(err)
	}
	certPEM, keyPEM, err := m1.CA.IssueServer("kontiner-api", []string{"localhost"}, []net.IP{net.ParseIP("127.0.0.1")})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := api.TLSConfig(m1.CA, certPEM, keyPEM)
	if err != nil {
		t.Fatal(err)
	}
	sw := &swapHandler{}
	sw.set(t, m1)
	srv := httptest.NewUnstartedServer(sw)
	srv.TLS = cfg
	srv.StartTLS()
	defer srv.Close()
	l := &lab{t: t, m: m1, srv: srv}

	wdir := t.TempDir()
	if err := l.join("w1", wdir, nil); err != nil {
		t.Fatal(err)
	}
	ex := newFakeExec()
	var log bytes.Buffer
	s := syncerFor(t, wdir, ex, &log)
	if phase := l.converge(l.apply("1.0"), s); phase != "Succeeded" {
		t.Fatalf("apply 1.0 = %s", phase)
	}
	var backup bytes.Buffer
	if err := master.Backup(dataDir, &backup); err != nil {
		t.Fatal(err)
	}
	backedUp := listedIDs(t, m1, "w1")

	// Work after the backup: a new version replaces the instances.
	if phase := l.converge(l.apply("2.0"), s); phase != "Succeeded" {
		t.Fatalf("apply 2.0 = %s", phase)
	}
	after := ex.runningIDs()
	if strings.Join(after, ",") == strings.Join(backedUp, ",") {
		t.Fatal("the update did not replace instances")
	}
	oldEpoch := s.cpEpoch

	// Restore, as `kt master restore` with the master stopped.
	m1.Close()
	newEpoch, err := master.Restore(dataDir, &backup)
	if err != nil {
		t.Fatal(err)
	}
	if newEpoch <= oldEpoch {
		t.Fatalf("restore epoch %d, before %d", newEpoch, oldEpoch)
	}
	m2, err := master.Bootstrap(dataDir)
	t.Cleanup(func() { m2.Close() })
	if err != nil {
		t.Fatal(err)
	}
	defer m2.Close()
	sw.set(t, m2)

	// A report made under the old epoch is refused as stale.
	_, err = s.API.ReportInstances(context.Background(), api.InstanceReport{FenceEpoch: s.epoch, ControlPlaneEpoch: oldEpoch})
	if !StaleEpoch(err) {
		t.Fatalf("report under the old epoch: %v", err)
	}
	if err := s.API.ReportStatus(context.Background(), api.StatusReport{FenceEpoch: s.epoch, ControlPlaneEpoch: oldEpoch, AgentVersion: s.Version}); !StaleEpoch(err) {
		t.Fatalf("heartbeat under the old epoch: %v", err)
	}

	// One sync round reconciles the worker to the restored state.
	if err := s.Sync(context.Background()); err != nil {
		t.Fatalf("first sync after restore: %v", err)
	}
	if s.cpEpoch != newEpoch {
		t.Errorf("worker epoch %d, master %d", s.cpEpoch, newEpoch)
	}
	if got, want := ex.runningIDs(), listedIDs(t, m2, "w1"); strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("running %v, restored state assigns %v", got, want)
	}
	for _, id := range after {
		for _, r := range ex.runningIDs() {
			if r == id {
				t.Errorf("%s (assigned after the backup) still runs", id)
			}
		}
	}
	if !strings.Contains(log.String(), "control plane restored") {
		t.Errorf("log:\n%s", log.String())
	}
	// Then the worker is in sync and its heartbeat counts again.
	if err := s.Sync(context.Background()); err != nil {
		t.Errorf("second sync: %v", err)
	}
	n, err := m2.Nodes.Get("w1")
	if err != nil || n.LastHeartbeat.Before(time.Now().Add(-time.Minute)) {
		t.Errorf("heartbeat after resync: %+v %v", n.LastHeartbeat, err)
	}

	// The restore started a hold; the worker's in-step report confirms it
	// (nothing unlisted runs, no volume copies), and the controller lifts
	// it.
	hs, err := m2.RestoreHoldStatus()
	if err != nil || !hs.Active || hs.Hold.Epoch != newEpoch {
		t.Fatalf("hold after restore: %+v %v", hs, err)
	}
	if _, ok := hs.Hold.Confirmed["w1"]; !ok {
		t.Errorf("w1 did not confirm: %+v", hs)
	}
	if err := m2.Reconcile(time.Now()); err != nil {
		t.Fatal(err)
	}
	if held, _ := m2.RestoreHoldActive(); held {
		t.Error("the hold did not lift once every worker confirmed")
	}
}
