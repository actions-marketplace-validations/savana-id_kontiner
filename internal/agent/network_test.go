package agent

import (
	"bytes"
	"context"
	"fmt"
	"sync"
	"testing"

	"github.com/savana-id/kontiner/internal/podnet"
)

// ipExec is a fakeExec whose instances have internal addresses.
type ipExec struct{ *fakeExec }

func (e ipExec) Instances() []ExecStatus {
	out := e.fakeExec.Instances()
	for i := range out {
		out[i].IP = fmt.Sprintf("10.88.0.%d", 10+len(out[i].InstanceID)%200)
	}
	return out
}

type fakeNet struct {
	mu    sync.Mutex
	plans []podnet.Plan
}

func (f *fakeNet) Apply(_ context.Context, p podnet.Plan) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.plans = append(f.plans, p)
	return nil
}

// The worker applies the master's plan every round and reports each
// instance's address, which then resolves as WORKLOAD.BOX.
func TestSyncAppliesNetworkPlan(t *testing.T) {
	l := newLab(t)
	dir := t.TempDir()
	if err := l.join("w1", dir, nil); err != nil {
		t.Fatal(err)
	}
	var log bytes.Buffer
	s := syncerFor(t, dir, ipExec{newFakeExec()}, &log)
	net := &fakeNet{}
	s.Net = net
	if phase := l.converge(l.apply("1.0"), s); phase != "Succeeded" {
		t.Fatalf("apply = %s\n%s", phase, log.String())
	}
	_ = s.Sync(context.Background())
	net.mu.Lock()
	last := net.plans[len(net.plans)-1]
	net.mu.Unlock()
	if last.Subnet != "10.88.0.0/24" || last.ClusterCIDR != podnet.DefaultClusterCIDR {
		t.Errorf("plan %+v", last)
	}
	if len(last.Names["web.web"]) == 0 {
		t.Errorf("reported addresses not in the names: %+v", last.Names)
	}
	insts, err := l.m.ListInstances()
	if err != nil || len(insts) == 0 || insts[0].IP == "" {
		t.Errorf("instances %+v %v", insts, err)
	}
}
