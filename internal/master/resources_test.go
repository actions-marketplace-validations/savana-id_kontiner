package master

import (
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/store"

	"github.com/savana-id/kontiner/internal/operation"
)

func TestResourceLists(t *testing.T) {
	l := newLab(t, node("a", 4000, "data"), node("b", 4000))
	if op := l.until(l.applyDoc(withIngress(shop("1", 2, ""))).ID, nil); op.Phase != operation.Succeeded {
		t.Fatalf("shop: %s %s", op.Phase, op.Reason)
	}
	if op := l.until(l.applyDoc(statefulDoc("1")).ID, nil); op.Phase != operation.Succeeded {
		t.Fatalf("db: %s %s", op.Phase, op.Reason)
	}
	b, _ := json.Marshal(map[string]any{"owner": "a", "generation": 3})
	l.m.KV.Put("volumeowner/data", b, 0)

	wls, err := l.m.ListWorkloads()
	if err != nil || len(wls) != 2 || wls[0].Box != "db" || wls[1].Name != "web" || wls[1].Ready != 2 || wls[1].Replicas != 2 {
		t.Errorf("workloads: %+v %v", wls, err)
	}
	svcs, _ := l.m.ListServices()
	if len(svcs) != 1 || svcs[0].Endpoints != 2 || svcs[0].Port != 80 || svcs[0].TargetPort != 8080 {
		t.Errorf("services: %+v", svcs)
	}
	ings, _ := l.m.ListIngresses()
	if len(ings) != 1 || ings[0].Host != "shop.lab.example" || ings[0].Backends != 2 {
		t.Errorf("ingresses: %+v", ings)
	}
	vols, _ := l.m.ListVolumes()
	if len(vols) != 1 || vols[0].Name != "data" || vols[0].Box != "db" || len(vols[0].Nodes) != 1 || vols[0].Nodes[0] != "a" ||
		vols[0].Owner != "a" || vols[0].Generation != 3 || vols[0].UsedBy == "" {
		t.Errorf("volumes: %+v", vols)
	}
	insts, _ := l.m.ListInstances()
	if len(insts) != 3 || insts[0].Box != "db" || insts[1].Phase != "Ready" || !insts[1].Ready {
		t.Errorf("instances: %+v", insts)
	}
	ops, _ := l.m.ListOperations()
	if len(ops) != 2 || ops[0].Target != "box/db" || !ops[0].CreatedAt.After(ops[1].CreatedAt) && !ops[0].CreatedAt.Equal(ops[1].CreatedAt) {
		t.Errorf("operations not newest first: %+v", ops)
	}
}

func TestCreateVolumeRules(t *testing.T) {
	l := newLab(t, node("a", 4000), node("b", 4000, "taken"))
	now := l.now
	if _, created, err := l.m.CreateVolume("data", "a", "ops/alice", now); err != nil || !created {
		t.Fatalf("create: %v %v", created, err)
	}
	if _, created, err := l.m.CreateVolume("data", "a", "ops/bob", now); err != nil || created {
		t.Errorf("same node again: created=%v %v", created, err)
	}
	if _, _, err := l.m.CreateVolume("data", "b", "ops/alice", now); !errors.Is(err, ErrVolumeExists) {
		t.Errorf("other node: %v", err)
	}
	if _, _, err := l.m.CreateVolume("taken", "a", "ops/alice", now); !errors.Is(err, ErrVolumeExists) {
		t.Errorf("held by b: %v", err)
	}
	if _, _, err := l.m.CreateVolume("Bad_Name", "a", "ops/alice", now); !errors.Is(err, ErrInvalidVolume) {
		t.Errorf("bad name: %v", err)
	}
	if _, _, err := l.m.CreateVolume("x", "nope", "ops/alice", now); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("unknown node: %v", err)
	}
	if got, _ := l.m.NodeVolumeRequests("a"); len(got) != 1 || got[0] != "data" {
		t.Errorf("requests for a: %v", got)
	}
	vols, _ := l.m.ListVolumes()
	if len(vols) != 2 || vols[0].Name != "data" || vols[0].Status != "Creating" || vols[0].Requested != "a" || vols[1].Status != "Ready" {
		t.Errorf("volumes: %+v", vols)
	}
	// The worker reports it; a report without a volume list keeps it.
	n, _ := l.m.Nodes.Get("a")
	l.m.ReportStatus("a", cluster.Report{AgentVersion: l.m.Version, FenceEpoch: n.FenceEpoch, At: now, Volumes: []string{"data"}})
	l.m.ReportStatus("a", cluster.Report{AgentVersion: l.m.Version, FenceEpoch: n.FenceEpoch, At: now})
	if n, _ := l.m.Nodes.Get("a"); !n.HasVolume("data") {
		t.Error("report without volumes dropped the list")
	}
	l.m.ReportStatus("a", cluster.Report{AgentVersion: l.m.Version, FenceEpoch: n.FenceEpoch, At: now, Volumes: []string{}})
	if n, _ := l.m.Nodes.Get("a"); n.HasVolume("data") {
		t.Error("an empty report kept the volume")
	}
}

func TestVolumeUsage(t *testing.T) {
	now := time.Now()
	n := func(v uint64) *uint64 { return &v }
	node := func(name string, seen time.Time, u map[string]cluster.VolumeUsage) cluster.Node {
		return cluster.Node{Name: name, LastHeartbeat: seen, VolumeUsage: u}
	}
	fenced := node("fenced", now, map[string]cluster.VolumeUsage{"v": {UsedBytes: n(1)}})
	fenced.Fenced = true
	nodes := map[string]cluster.Node{
		"a":      node("a", now, map[string]cluster.VolumeUsage{"v": {UsedBytes: n(5), LimitBytes: n(9)}, "empty": {UsedBytes: n(0), Unlimited: true}}),
		"b":      node("b", now, map[string]cluster.VolumeUsage{"v": {UsedBytes: n(7), Unlimited: true}}),
		"silent": node("silent", now.Add(-HeartbeatGrace-time.Second), map[string]cluster.VolumeUsage{"v": {UsedBytes: n(1)}}),
		"older":  node("older", now, nil),
		"fenced": fenced,
	}
	for name, c := range map[string]struct {
		v    VolumeSummary
		want string
	}{
		"limited":              {VolumeSummary{Name: "v", Nodes: []string{"a"}}, `{"usedBytes":5,"limitBytes":9}`},
		"empty, no limit":      {VolumeSummary{Name: "empty", Nodes: []string{"a"}}, `{"usedBytes":0,"unlimited":true}`},
		"the owner's copy":     {VolumeSummary{Name: "v", Nodes: []string{"a", "b"}, Owner: "b"}, `{"usedBytes":7,"unlimited":true}`},
		"two copies, no owner": {VolumeSummary{Name: "v", Nodes: []string{"a", "b"}}, `null`},
		"owner without a copy": {VolumeSummary{Name: "v", Nodes: []string{"a"}, Owner: "older"}, `null`},
		"silent worker":        {VolumeSummary{Name: "v", Nodes: []string{"silent"}}, `null`},
		"older worker":         {VolumeSummary{Name: "v", Nodes: []string{"older"}}, `null`},
		"fenced":               {VolumeSummary{Name: "v", Nodes: []string{"fenced"}}, `null`},
		"nowhere":              {VolumeSummary{Name: "v"}, `null`},
	} {
		if got, _ := json.Marshal(volumeUsage(c.v, nodes, now)); string(got) != c.want {
			t.Errorf("%s: %s, want %s", name, got, c.want)
		}
	}
}
