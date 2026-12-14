package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/volume"
)

func TestVolumeState(t *testing.T) {
	e := newEnv(t)
	w1 := e.joinLive("w1")
	e.joinLive("w2")
	_, list := e.do(w1, "GET", "/api/v1/nodes/w1/assignments", nil)
	cp := int64(list["controlPlaneEpoch"].(float64))

	b, _ := json.Marshal(volume.Ownership{Owner: "w2", Generation: 3})
	e.m.KV.Put("volumeowner/pg-data", b, 0)
	mv, err := e.m.Operations.CreateRequest(operation.Request{Type: master.MoveOperation, Target: "workload/shop/db", Also: []string{"volume/pg-data"}})
	if err != nil {
		t.Fatal(err)
	}
	done, _ := e.m.Operations.Create(master.MoveOperation, "workload/other/x", "")
	e.m.Operations.Advance(done.ID, operation.Failed, "x")

	code, out := e.do(w1, "POST", "/api/v1/nodes/w1/volume-state", VolumeStateRequest{ControlPlaneEpoch: cp, Names: []string{"pg-data", "logs"}})
	if code != http.StatusOK {
		t.Fatalf("%d %v", code, out)
	}
	raw, _ := json.Marshal(out)
	var vs VolumeState
	json.Unmarshal(raw, &vs)
	if o, ok := vs.Owners["pg-data"]; !ok || o.Owner != "w2" || o.Generation != 3 {
		t.Errorf("owners = %+v", vs.Owners)
	}
	if _, ok := vs.Owners["logs"]; ok {
		t.Error("a never-moved volume has a record")
	}
	if len(vs.RunningMoves) != 1 || vs.RunningMoves[0] != mv.ID {
		t.Errorf("running moves = %v, want only %s", vs.RunningMoves, mv.ID)
	}

	// Refusals: stale control-plane epoch, another node, bad names, roles,
	// fenced node.
	if code, out := e.do(w1, "POST", "/api/v1/nodes/w1/volume-state", VolumeStateRequest{ControlPlaneEpoch: cp + 1, Names: []string{"pg-data"}}); code != 409 || errCode(out) != CodeStaleEpoch {
		t.Errorf("stale epoch: %d %v", code, out)
	}
	if code, _ := e.do(w1, "POST", "/api/v1/nodes/w2/volume-state", VolumeStateRequest{ControlPlaneEpoch: cp}); code != 403 {
		t.Errorf("other node: %d", code)
	}
	if code, _ := e.do(w1, "POST", "/api/v1/nodes/w1/volume-state", VolumeStateRequest{ControlPlaneEpoch: cp, Names: []string{"../etc"}}); code != 400 {
		t.Errorf("bad name: %d", code)
	}
	many := strings.Split(strings.Repeat("a,", MaxVolumeStateNames+1), ",")[:MaxVolumeStateNames+1]
	if code, _ := e.do(w1, "POST", "/api/v1/nodes/w1/volume-state", VolumeStateRequest{ControlPlaneEpoch: cp, Names: many}); code != 400 {
		t.Errorf("too many names: %d", code)
	}
	if code, _ := e.do(e.role("alice", ca.RoleOperator), "POST", "/api/v1/nodes/w1/volume-state", VolumeStateRequest{ControlPlaneEpoch: cp}); code != 403 {
		t.Errorf("operator: %d", code)
	}
	e.m.Nodes.Fence("w1", nil, nil, time.Now())
	if code, _ := e.do(w1, "POST", "/api/v1/nodes/w1/volume-state", VolumeStateRequest{ControlPlaneEpoch: cp, Names: []string{"pg-data"}}); code != 403 {
		t.Errorf("fenced node: %d", code)
	}
}
