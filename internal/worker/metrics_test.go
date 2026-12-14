package worker

import (
	"context"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/volume"
)

func TestMetricsHandlerReadsNamedVolumes(t *testing.T) {
	a := Agent{Layout: NewLayout(t.TempDir()), State: State{NodeName: "worker-a"}}
	store := volume.NewStore(a.Layout.Volumes, volume.DirSubvolumer{})
	if _, err := store.Create(context.Background(), "notes-data", "worker-a"); err != nil {
		t.Fatal(err)
	}
	res := httptest.NewRecorder()
	a.MetricsHandler().ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if res.Code != http.StatusOK ||
		!strings.Contains(res.Body.String(), `kontiner_agent_up{worker="worker-a"} 1`) ||
		!strings.Contains(res.Body.String(), `kontiner_volume_generation{volume="notes-data",worker="worker-a"} 1`) {
		t.Fatalf("unexpected metrics: %d %s", res.Code, res.Body)
	}
}

func TestMetricsServerStopsOnCancellation(t *testing.T) {
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer listener.Close()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	a := Agent{Layout: NewLayout(t.TempDir()), State: State{NodeID: "worker-id"}}
	done := make(chan error, 1)
	go func() { done <- a.serveMetrics(ctx, listener) }()

	client := &http.Client{Timeout: 5 * time.Second}
	response, err := client.Get("http://" + listener.Addr().String() + "/metrics")
	if err != nil {
		t.Fatal(err)
	}
	response.Body.Close()
	if response.StatusCode != http.StatusOK {
		t.Fatalf("unexpected scrape status: %d", response.StatusCode)
	}
	cancel()
	select {
	case err := <-done:
		if err != nil {
			t.Fatal(err)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("metrics server did not stop")
	}
}

func TestMetricsHandlerReportsContainerUsage(t *testing.T) {
	root := t.TempDir()
	cg := func(id, cpu, mem string) string {
		dir := root + "/" + id
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
		os.WriteFile(dir+"/cpu.stat", []byte("usage_usec "+cpu+"\n"), 0o644)
		if mem != "" {
			os.WriteFile(dir+"/memory.current", []byte(mem+"\n"), 0o644)
		}
		return dir
	}
	a := Agent{Layout: NewLayout(t.TempDir()), State: State{NodeName: "worker-a"}}
	a.Instances = func() []RunningInstance {
		return []RunningInstance{
			{ID: "i-1", Workload: "web", CgroupDir: cg("i-1", "2500000", "1048576")},
			{ID: "i-2", Workload: "web", CgroupDir: cg("i-2", "1000", "")}, // no memory controller
			{ID: "i-gone", Workload: "web", CgroupDir: root + "/missing"},  // stopped mid-scrape
		}
	}
	res := httptest.NewRecorder()
	a.MetricsHandler().ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := res.Body.String()
	for _, want := range []string{
		"# TYPE kontiner_container_cpu_usage_seconds_total counter",
		`kontiner_container_cpu_usage_seconds_total{instance="i-1",worker="worker-a",workload="web"} 2.5`,
		`kontiner_container_cpu_usage_seconds_total{instance="i-2",worker="worker-a",workload="web"} 0.001`,
		`kontiner_container_memory_bytes{instance="i-1",worker="worker-a",workload="web"} 1048576`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}
	if res.Code != http.StatusOK || strings.Contains(body, "i-gone") ||
		strings.Contains(body, `kontiner_container_memory_bytes{instance="i-2"`) {
		t.Errorf("unexpected output (%d):\n%s", res.Code, body)
	}
}
