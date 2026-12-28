package master

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
)

func TestHostGauges(t *testing.T) {
	now := time.Unix(1000, 0)
	size := cluster.Resources{CPUMillis: 4500, MemBytes: 800}
	nodes := []cluster.Node{
		{Name: "idle", LastHeartbeat: now.Add(-HeartbeatGrace), Usage: &cluster.NodeUsage{CPUCores: new(0.0), MemoryBytes: new(uint64(300)), Capacity: size, DiskBytes: 900}},
		{Name: "first", LastHeartbeat: now, Usage: &cluster.NodeUsage{MemoryBytes: new(uint64(400)), Capacity: size}},
		{Name: "silent", LastHeartbeat: now.Add(-HeartbeatGrace - time.Second), Usage: &cluster.NodeUsage{CPUCores: new(1.0), Capacity: size}},
		{Name: "older", LastHeartbeat: now},
	}
	var got []string
	for _, g := range hostGauges(nodes, now) {
		for _, s := range g.Samples {
			got = append(got, fmt.Sprint(strings.TrimPrefix(g.Name, "kontiner_worker_"), " ", s.Labels["worker"], " ", s.Value))
		}
	}
	want := `host_cpu_used_cores idle 0
host_memory_used_bytes idle 300
host_memory_used_bytes first 400
host_cpu_cores idle 4.5
host_cpu_cores first 4.5
host_memory_bytes idle 800
host_memory_bytes first 800
disk_size_bytes idle 900`
	if s := strings.Join(got, "\n"); s != want {
		t.Errorf("got\n%s\nwant\n%s", s, want)
	}
}
