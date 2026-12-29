package master

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/hpa"
	"github.com/savana-id/kontiner/internal/metrics"
	"github.com/savana-id/kontiner/internal/vertical"
)

func TestMetricsHandlerReportsStoreStateAndTargets(t *testing.T) {
	m, err := Bootstrap(t.TempDir())
	t.Cleanup(func() { m.Close() })
	if err != nil {
		t.Fatal(err)
	}
	const workerName = "worker\"a"
	if err := m.Nodes.Register(cluster.Node{Name: workerName, Arch: "amd64"}); err != nil {
		t.Fatal(err)
	}
	if _, err := m.Operations.Create(MoveOperation, "notes-data", "private-retry-key"); err != nil {
		t.Fatal(err)
	}
	handler, err := m.MetricsHandler([]metrics.Target{{Address: "127.0.0.1:9108", Role: "worker", Worker: workerName}})
	if err != nil {
		t.Fatal(err)
	}

	res := httptest.NewRecorder()
	handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	if res.Code != http.StatusOK || !strings.Contains(res.Header().Get("Content-Type"), "version=0.0.4") {
		t.Fatalf("metrics response: %d %v", res.Code, res.Header())
	}
	body := res.Body.String()
	for _, metric := range []string{`kontiner_scheduler_node_schedulable{worker="worker\"a"} 1`, `kontiner_volume_moves{phase="Pending"} 1`} {
		if !strings.Contains(body, metric) {
			t.Fatalf("missing %s in %s", metric, body)
		}
	}
	if strings.Contains(body, "private-retry-key") || strings.Contains(body, "notes-data") {
		t.Fatal("operation data leaked into metrics")
	}

	res = httptest.NewRecorder()
	handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/api/v1/metrics/targets", nil))
	var groups []struct {
		Targets []string
		Labels  map[string]string
	}
	if res.Code != http.StatusOK || json.Unmarshal(res.Body.Bytes(), &groups) != nil ||
		len(groups) != 1 || len(groups[0].Targets) != 1 || groups[0].Targets[0] != "127.0.0.1:9108" ||
		groups[0].Labels["worker"] != workerName {
		t.Fatalf("unexpected discovery response: %d %s", res.Code, res.Body)
	}
}

func TestMetricsHandlerReportsHPAStatus(t *testing.T) {
	m, err := Bootstrap(t.TempDir())
	t.Cleanup(func() { m.Close() })
	if err != nil {
		t.Fatal(err)
	}
	m.Autoscaler = hpa.New()
	spec := hpa.Spec{MinReplicas: 1, MaxReplicas: 10, TargetCPUUtilization: 0.5}
	_, err = m.Autoscaler.Evaluate("web", spec, hpa.Input{
		Now: time.Unix(1000, 0), Current: 2, RequestCores: 1, Placed: 3,
		Replicas: []hpa.Replica{{InstanceID: "a", Ready: true, HasSample: true, UsedCores: 0.75},
			{InstanceID: "b", Ready: true, HasSample: true, UsedCores: 0.75}},
	})
	if err != nil {
		t.Fatal(err)
	}
	handler, err := m.MetricsHandler(nil)
	if err != nil {
		t.Fatal(err)
	}
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := res.Body.String()
	// util 0.75 / target 0.5 → ceil(2*1.5) = 3 desired; 3 placed → 0 pending.
	for _, want := range []string{
		`kontiner_hpa_cpu_utilization_ratio{workload="web"} 0.75`,
		`kontiner_hpa_target_cpu_utilization_ratio{workload="web"} 0.5`,
		`kontiner_hpa_replicas{state="current",workload="web"} 2`,
		`kontiner_hpa_replicas{state="desired",workload="web"} 3`,
		`kontiner_hpa_pending_replicas{workload="web"} 0`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}
}

func TestMetricsHandlerReportsVerticalRecommendations(t *testing.T) {
	m, err := Bootstrap(t.TempDir())
	t.Cleanup(func() { m.Close() })
	if err != nil {
		t.Fatal(err)
	}
	m.Vertical = vertical.NewBoard()
	cur := vertical.Resources{Requests: cluster.Resources{CPUMillis: 1000, MemBytes: 512 << 20}}
	rec := vertical.Recommendation{Sufficient: true, Change: true,
		Resources: vertical.Resources{Requests: cluster.Resources{CPUMillis: 250, MemBytes: 128 << 20}}}
	m.Vertical.Set(vertical.Status{Workload: "web", Current: cur, Recommendation: rec})
	m.Vertical.Set(vertical.Status{Workload: "new", Current: cur}) // insufficient data
	handler, err := m.MetricsHandler(nil)
	if err != nil {
		t.Fatal(err)
	}
	res := httptest.NewRecorder()
	handler.ServeHTTP(res, httptest.NewRequest(http.MethodGet, "/metrics", nil))
	body := res.Body.String()
	for _, want := range []string{
		`kontiner_vertical_cpu_cores{bound="request",source="current",workload="web"} 1`,
		`kontiner_vertical_cpu_cores{bound="request",source="recommended",workload="web"} 0.25`,
		`kontiner_vertical_memory_bytes{bound="request",source="recommended",workload="web"} 134217728`,
		`kontiner_vertical_resize_recommended{workload="web"} 1`,
		`kontiner_vertical_cpu_cores{bound="request",source="current",workload="new"} 1`,
	} {
		if !strings.Contains(body, want) {
			t.Errorf("missing %q in:\n%s", want, body)
		}
	}
	for _, bad := range []string{`source="recommended",workload="new"`, `resize_recommended{workload="new"}`, `bound="limit"`} {
		if strings.Contains(body, bad) {
			t.Errorf("unexpected %q in:\n%s", bad, body)
		}
	}
}
