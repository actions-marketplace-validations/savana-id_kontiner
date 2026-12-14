package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/master"
)

func TestListBoxes(t *testing.T) {
	e := newEnv(t)
	w1 := e.joinLive("w1")
	op := e.role("alice", ca.RoleOperator)
	for _, name := range []string{"web", "api"} {
		doc := strings.ReplaceAll(strings.Replace(webManifest, "IMAGE", "1", 1), "web", name)
		if code, body := e.apply(op, doc, "", ""); code != http.StatusAccepted {
			t.Fatalf("apply %s: %d %s", name, code, body)
		}
	}
	// One instance of web becomes ready on w1.
	e.m.Reconcile(time.Now())
	_, list := e.do(w1, "GET", "/api/v1/nodes/w1/assignments", nil)
	var rep InstanceReport
	rep.ControlPlaneEpoch = int64(list["controlPlaneEpoch"].(float64))
	for _, it := range list["items"].([]any) {
		a := it.(map[string]any)
		if a["box"] == "web" && len(rep.Instances) == 0 {
			rep.Instances = append(rep.Instances, master.InstanceStatus{InstanceID: a["instanceID"].(string),
				PlacementGeneration: uint64(a["placementGeneration"].(float64)), Phase: instance.PhaseReady, Ready: true})
		}
	}
	if code, out := e.do(w1, "POST", "/api/v1/nodes/w1/instances", rep); code != http.StatusOK {
		t.Fatalf("report: %d %v", code, out)
	}

	get := func(c *http.Client) (int, []master.BoxSummary) {
		code, out := e.do(c, "GET", "/api/v1/boxes", nil)
		raw, _ := json.Marshal(out["items"])
		var items []master.BoxSummary
		json.Unmarshal(raw, &items)
		return code, items
	}
	code, items := get(op)
	if code != http.StatusOK || len(items) != 2 || items[0].Name != "api" || items[1].Name != "web" {
		t.Fatalf("operator list: %d %+v", code, items)
	}
	web := items[1]
	if web.Revision != 1 || web.Instances != 2 || web.Ready != 1 || web.LastOperation == "" || web.LastOperationPhase == "" {
		t.Errorf("web summary: %+v", web)
	}
	if items[0].Ready != 0 {
		t.Errorf("api summary: %+v", items[0])
	}
	// A deployer limited to web sees only web; workers may not list.
	cert, key, _ := e.m.CA.IssueClientFor("ci", ca.RoleDeployer, time.Hour, "web")
	if code, items := get(e.client(cert, key)); code != http.StatusOK || len(items) != 1 || items[0].Name != "web" {
		t.Errorf("scoped deployer: %d %+v", code, items)
	}
	if code, _ := e.do(w1, "GET", "/api/v1/boxes", nil); code != http.StatusForbidden {
		t.Errorf("worker listed boxes: %d", code)
	}
}
