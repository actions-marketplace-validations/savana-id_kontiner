package scheduler

import (
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
)

func TestFitRequiresLiveNode(t *testing.T) {
	now := time.Now()
	base := cluster.Node{Name: "n", Allocatable: cluster.Resources{CPUMillis: 1000, MemBytes: 1 << 30}}
	req := Request{Resources: cluster.Resources{CPUMillis: 100}, Now: now}

	never := base
	if ok, why := Fit(never, req); ok || !strings.Contains(why, "not reported since it joined") {
		t.Errorf("never reported: %v %q", ok, why)
	}
	stale := base
	stale.LastHeartbeat = now.Add(-time.Minute)
	if ok, why := Fit(stale, req); ok || !strings.Contains(why, "no heartbeat for 1m0s") {
		t.Errorf("stale: %v %q", ok, why)
	}
	fresh := base
	fresh.LastHeartbeat = now.Add(-5 * time.Second)
	if ok, why := Fit(fresh, req); !ok {
		t.Errorf("fresh node refused: %q", why)
	}
	// A custom grace applies; without Now, liveness is not checked.
	if ok, _ := Fit(fresh, Request{Now: now, HeartbeatGrace: time.Second}); ok {
		t.Error("custom grace ignored")
	}
	if ok, _ := Fit(never, Request{}); !ok {
		t.Error("liveness checked without Now")
	}
}
