package sdk_test

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/cluster"
)

func TestVolumeUsage(t *testing.T) {
	cl := startCluster(t)
	n := func(v uint64) *uint64 { return &v }
	for name, rep := range map[string]cluster.Report{
		"measured": {At: time.Now(), Volumes: []string{"limited", "open", "plain"}, VolumeUsage: map[string]cluster.VolumeUsage{
			"limited": {UsedBytes: n(0), LimitBytes: n(20 << 30)}, "open": {UsedBytes: n(4096), Unlimited: true}}},
		"older":  {At: time.Now(), Volumes: []string{"on-older"}},
		"silent": {At: time.Now().Add(-time.Hour), Volumes: []string{"on-silent"}, VolumeUsage: map[string]cluster.VolumeUsage{"on-silent": {UsedBytes: n(1)}}},
	} {
		if err := cl.m.Nodes.Register(cluster.Node{Name: name, Cordoned: true}); err != nil {
			t.Fatal(err)
		}
		if _, err := cl.m.Nodes.ApplyReport(name, rep); err != nil {
			t.Fatal(err)
		}
	}
	vols, err := cl.client(t, "ops", ca.RoleOperator).ListVolumes(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	got := map[string]string{}
	for _, v := range vols {
		b, _ := json.Marshal(v.Usage)
		got[v.Name] = string(b)
	}
	for name, want := range map[string]string{
		"limited": `{"usedBytes":0,"limitBytes":21474836480}`, "open": `{"usedBytes":4096,"unlimited":true}`,
		"plain": "null", "on-older": "null", "on-silent": "null",
	} {
		if got[name] != want {
			t.Errorf("%s: %s, want %s", name, got[name], want)
		}
	}
}
