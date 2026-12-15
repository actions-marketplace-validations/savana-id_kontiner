package dashboards

import (
	"bytes"
	"encoding/json"
	"flag"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strings"
	"testing"
)

var update = flag.Bool("update", false, "rewrite the provisioned dashboard JSON files")

const (
	dashboardDir = "../../examples/observability/dashboards"
	providerFile = "../../examples/observability/dashboards.yml"
	containerfil = "../../examples/observability/Containerfile.grafana"
	imageDashDir = "/etc/grafana/dashboards/kontiner"
)

// TestGolden keeps the shipped JSON identical to the Go definitions.
func TestGolden(t *testing.T) {
	want := map[string][]byte{}
	for _, d := range All() {
		b, err := Render(d)
		if err != nil {
			t.Fatal(err)
		}
		want[d.UID+".json"] = b
	}
	if *update {
		if err := os.MkdirAll(dashboardDir, 0o755); err != nil {
			t.Fatal(err)
		}
		old, _ := filepath.Glob(filepath.Join(dashboardDir, "*.json"))
		for _, p := range old {
			if _, keep := want[filepath.Base(p)]; !keep {
				os.Remove(p)
			}
		}
		for name, b := range want {
			if err := os.WriteFile(filepath.Join(dashboardDir, name), b, 0o644); err != nil {
				t.Fatal(err)
			}
		}
	}
	files, _ := filepath.Glob(filepath.Join(dashboardDir, "*.json"))
	if len(files) != len(want) {
		t.Errorf("found %d dashboard files, want %d (run: go test ./internal/dashboards -update)", len(files), len(want))
	}
	for name, b := range want {
		got, err := os.ReadFile(filepath.Join(dashboardDir, name))
		if err != nil {
			t.Errorf("%s: %v (run: go test ./internal/dashboards -update)", name, err)
			continue
		}
		if !bytes.Equal(got, b) {
			t.Errorf("%s is out of date (run: go test ./internal/dashboards -update)", name)
		}
	}
}

// TestRequiredDashboards covers every area listed in KON-4.6.
func TestRequiredDashboards(t *testing.T) {
	have := map[string]bool{}
	for _, d := range All() {
		if have[d.UID] {
			t.Errorf("duplicate dashboard uid %s", d.UID)
		}
		have[d.UID] = true
	}
	for _, uid := range []string{
		"kontiner-cluster", "kontiner-workloads", "kontiner-volumes",
		"kontiner-ingress", "kontiner-scaling", "kontiner-control-plane", "kontiner-logs", "kontiner-vault-demo",
	} {
		if !have[uid] {
			t.Errorf("missing required dashboard %s", uid)
		}
	}
}

// TestRenderedStructure validates the JSON Grafana will provision.
func TestRenderedStructure(t *testing.T) {
	for _, d := range All() {
		b, err := Render(d)
		if err != nil {
			t.Fatal(err)
		}
		var doc struct {
			UID    string `json:"uid"`
			Panels []struct {
				ID         int                      `json:"id"`
				Type       string                   `json:"type"`
				Datasource map[string]string        `json:"datasource"`
				GridPos    struct{ H, W, X, Y int } `json:"gridPos"`
				Targets    []struct {
					Expr string `json:"expr"`
				} `json:"targets"`
			} `json:"panels"`
		}
		if err := json.Unmarshal(b, &doc); err != nil {
			t.Fatalf("%s: invalid JSON: %v", d.UID, err)
		}
		if len(doc.Panels) == 0 {
			t.Errorf("%s: no panels", d.UID)
		}
		ids := map[int]bool{}
		for _, p := range doc.Panels {
			if ids[p.ID] {
				t.Errorf("%s: duplicate panel id %d", d.UID, p.ID)
			}
			ids[p.ID] = true
			uid := p.Datasource["uid"]
			if uid != PrometheusUID && uid != LokiUID {
				t.Errorf("%s panel %d: datasource uid %q is not provisioned", d.UID, p.ID, uid)
			}
			if p.GridPos.X+p.GridPos.W > 24 {
				t.Errorf("%s panel %d: overflows the 24-column grid", d.UID, p.ID)
			}
			if len(p.Targets) == 0 || strings.TrimSpace(p.Targets[0].Expr) == "" {
				t.Errorf("%s panel %d: no query", d.UID, p.ID)
			}
		}
	}
}

var gaugeName = regexp.MustCompile(`Name:\s*"(kontiner_[a-z0-9_]+)"`)

// exportedMetrics scans the exporter sources for metric definitions, so the
// contract tracks the code rather than a hand-kept list.
func exportedMetrics(t *testing.T) map[string]bool {
	t.Helper()
	out := map[string]bool{}
	err := filepath.WalkDir("..", func(p string, e fs.DirEntry, err error) error {
		if err != nil {
			return err
		}
		if e.IsDir() && e.Name() == "dashboards" {
			return filepath.SkipDir
		}
		if e.IsDir() || !strings.HasSuffix(p, ".go") || strings.HasSuffix(p, "_test.go") {
			return nil
		}
		b, err := os.ReadFile(p)
		if err != nil {
			return err
		}
		for _, m := range gaugeName.FindAllStringSubmatch(string(b), -1) {
			out[m[1]] = true
		}
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	if len(out) == 0 {
		t.Fatal("found no exported metrics; scanner is broken")
	}
	return out
}

func referencedMetrics() map[string][]string {
	refs := map[string][]string{}
	for _, d := range All() {
		for _, p := range d.Panels {
			if p.DS != Prometheus {
				continue
			}
			for _, tg := range p.Targets {
				for _, m := range MetricsIn(tg.Expr) {
					refs[m] = append(refs[m], d.UID+"/"+p.Title)
				}
			}
		}
	}
	return refs
}

// TestMetricContract: every metric on a dashboard is exported now, external,
// or explicitly planned with an owning ticket; every exported metric is shown
// somewhere; and nothing is both exported and still marked planned.
func TestMetricContract(t *testing.T) {
	exported := exportedMetrics(t)
	refs := referencedMetrics()

	for m, where := range refs {
		_, planned := Planned[m]
		if !exported[m] && !planned && !External[m] {
			t.Errorf("metric %s (used by %v) is neither exported, external, nor planned", m, where)
		}
	}
	for m := range exported {
		if _, planned := Planned[m]; planned {
			t.Errorf("metric %s is exported now; remove it from Planned", m)
		}
		if len(refs[m]) == 0 {
			t.Errorf("exported metric %s is not shown on any dashboard", m)
		}
	}
	for m, ticket := range Planned {
		if len(refs[m]) == 0 {
			t.Errorf("planned metric %s (%s) is not used by any panel; drop it", m, ticket)
		}
	}
}

// TestPlannedPanelsAreAnnotated: panels waiting on a planned metric say so.
func TestPlannedPanelsAreAnnotated(t *testing.T) {
	for _, d := range All() {
		for _, p := range d.Panels {
			pending := p.pendingMetrics()
			desc := p.description()
			for _, m := range pending {
				if !strings.Contains(desc, m) || !strings.Contains(desc, Planned[m]) {
					t.Errorf("%s/%s: description does not name pending metric %s", d.UID, p.Title, m)
				}
			}
			if len(pending) == 0 && strings.Contains(desc, "Belum ada data") {
				t.Errorf("%s/%s: annotated as pending but uses no planned metric", d.UID, p.Title)
			}
		}
	}
}

// TestCoverageReport logs which panels have live data today, as the checklist
// for "verify every important element shows" until integration lands.
func TestCoverageReport(t *testing.T) {
	var live, waiting []string
	for _, d := range All() {
		for _, p := range d.Panels {
			name := d.UID + "/" + p.Title
			if len(p.pendingMetrics()) > 0 {
				waiting = append(waiting, name)
			} else {
				live = append(live, name)
			}
		}
	}
	sort.Strings(live)
	sort.Strings(waiting)
	t.Logf("panels with a data source today: %d; waiting on planned metrics: %d", len(live), len(waiting))
	if len(live) == 0 {
		t.Error("no dashboard panel has live data")
	}
}

func TestMetricsIn(t *testing.T) {
	got := MetricsIn(`sum(rate(kontiner_ingress_requests_total{status=~"5..",job="kontiner_fake"}[5m])) / up`)
	want := []string{"kontiner_ingress_requests_total", "up"}
	if strings.Join(got, ",") != strings.Join(want, ",") {
		t.Errorf("MetricsIn = %v, want %v (quoted label values must be ignored)", got, want)
	}
}

// TestProvisioningWiring checks the provider path matches where the image
// copies the dashboards, so Grafana finds them on an empty data volume.
func TestProvisioningWiring(t *testing.T) {
	provider, err := os.ReadFile(providerFile)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(provider), "path: "+imageDashDir) {
		t.Errorf("dashboards.yml must point at %s", imageDashDir)
	}
	cf, err := os.ReadFile(containerfil)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"COPY dashboards.yml /etc/grafana/provisioning/dashboards/kontiner.yml",
		"COPY dashboards/ " + imageDashDir + "/",
	} {
		if !strings.Contains(string(cf), want) {
			t.Errorf("Containerfile.grafana missing %q", want)
		}
	}
}
