package api

import (
	"encoding/json"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/deploy"
	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/master"
)

const webManifest = `apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: web}
spec: {members: [{kind: Workload, name: web}]}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: web}
spec:
  image: registry.lab.example/web:IMAGE
  replicas: 2
  resources: {requests: {cpu: 100m, memory: 64Mi}}
`

func (e *env) apply(c *http.Client, manifest, key, query string) (int, []byte) {
	e.t.Helper()
	req, _ := http.NewRequest("POST", e.srv.URL+"/api/v1/apply"+query, strings.NewReader(manifest))
	req.Header.Set("Content-Type", "application/yaml")
	if key != "" {
		req.Header.Set("Idempotency-Key", key)
	}
	res, err := c.Do(req)
	if err != nil {
		e.t.Fatal(err)
	}
	defer res.Body.Close()
	body, _ := io.ReadAll(res.Body)
	return res.StatusCode, body
}

func TestApplyOverAPI(t *testing.T) {
	e := newEnv(t)
	op := e.role("ci", ca.RoleOperator)
	m1 := strings.Replace(webManifest, "IMAGE", "1", 1)

	// Only operators may apply.
	if code, _ := e.apply(e.role("prom", ca.RoleMonitoring), m1, "", ""); code != http.StatusForbidden {
		t.Errorf("monitoring apply = %d", code)
	}
	// Dry run validates without recording.
	if code, body := e.apply(op, m1, "", "?dryRun=true"); code != http.StatusOK || !strings.Contains(string(body), `"valid":true`) {
		t.Errorf("dry run = %d %s", code, body)
	}
	if code, _ := e.do(op, "GET", "/api/v1/boxes/web", nil); code != http.StatusNotFound {
		t.Errorf("dry run recorded the box: %d", code)
	}
	// Every problem is listed.
	code, body := e.apply(op, strings.Replace(m1, "replicas: 2", "replica: 2", 1), "", "")
	var inv InvalidManifest
	_ = json.Unmarshal(body, &inv)
	if code != http.StatusBadRequest || inv.Error.Code != CodeInvalid || len(inv.Error.Problems) == 0 {
		t.Errorf("invalid manifest = %d %s", code, body)
	}

	code, body = e.apply(op, m1, "run-1", "")
	var res ApplyResponse
	if err := json.Unmarshal(body, &res); code != http.StatusAccepted || err != nil {
		t.Fatalf("apply = %d %s", code, body)
	}
	if res.Box != "web" || res.Revision != 1 || res.Phase != "Pending" || !res.Changed || len(res.Members) != 1 {
		t.Errorf("result = %+v", res)
	}
	// The CLI and the CI action consume the same contract.
	if _, err := deploy.Parse(body); err != nil {
		t.Errorf("not a deploy.Result: %v", err)
	}
	// Retry with the same key: same operation.
	_, body = e.apply(op, m1, "run-1", "")
	var again ApplyResponse
	_ = json.Unmarshal(body, &again)
	if again.OperationID != res.OperationID || again.Changed {
		t.Errorf("retry = %+v", again)
	}
	// Another apply while one is in progress.
	if code, body := e.apply(op, strings.Replace(webManifest, "IMAGE", "2", 1), "run-2", ""); code != http.StatusConflict {
		t.Errorf("concurrent apply = %d %s", code, body)
	}
	// Result endpoint for `--wait` polling.
	code, out := e.do(op, "GET", "/api/v1/operations/"+res.OperationID+"/result", nil)
	if code != http.StatusOK || out["box"] != "web" || out["phase"] != "Pending" {
		t.Errorf("result endpoint = %d %v", code, out)
	}
	// Abort records who did it and frees the Box.
	code, out = e.do(op, "POST", "/api/v1/operations/"+res.OperationID+"/abort", AbortRequest{Reason: "wrong image"})
	if code != http.StatusOK || out["phase"] != "Aborted" || !strings.Contains(out["reason"].(string), "ci: wrong image") {
		t.Errorf("abort = %d %v", code, out)
	}
	if code, out := e.do(op, "POST", "/api/v1/operations/"+res.OperationID+"/abort", AbortRequest{}); errCode(out) != CodeConflict {
		t.Errorf("abort twice = %d %v", code, out)
	}
	if code, body := e.apply(op, strings.Replace(webManifest, "IMAGE", "2", 1), "run-2", ""); code != http.StatusAccepted || !strings.Contains(string(body), `"revision":2`) {
		t.Errorf("apply after abort = %d %s", code, body)
	}
	code, out = e.do(op, "GET", "/api/v1/boxes/web", nil)
	if code != http.StatusOK || out["revision"].(float64) != 2 {
		t.Errorf("box = %d %v", code, out)
	}
	// Workers cannot read desired state.
	if code, _ := e.do(e.join("w1"), "GET", "/api/v1/boxes/web", nil); code != http.StatusForbidden {
		t.Errorf("worker read box = %d", code)
	}
}

func TestRolloutOverAPI(t *testing.T) {
	e := newEnv(t)
	op := e.role("ci", ca.RoleOperator)
	w1 := e.joinLive("w1")
	w2 := e.joinLive("w2")
	code, body := e.apply(op, strings.Replace(webManifest, "IMAGE", "1", 1), "", "")
	var res ApplyResponse
	if json.Unmarshal(body, &res); code != http.StatusAccepted {
		t.Fatalf("apply %d %s", code, body)
	}
	if err := e.m.Reconcile(time.Now()); err != nil {
		t.Fatal(err)
	}
	// Each worker sees only its own assignments; neither can read the other's.
	if code, _ := e.do(w1, "GET", "/api/v1/nodes/w2/assignments", nil); code != http.StatusForbidden {
		t.Errorf("cross-node read = %d", code)
	}
	total := 0
	for name, c := range map[string]*http.Client{"w1": w1, "w2": w2} {
		var list AssignmentList
		req, _ := http.NewRequest("GET", e.srv.URL+"/api/v1/nodes/"+name+"/assignments", nil)
		r, err := c.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		json.NewDecoder(r.Body).Decode(&list)
		r.Body.Close()
		var rep InstanceReport
		for _, a := range list.Items {
			total++
			if a.Image != "registry.lab.example/web:1" || a.Node != name {
				t.Errorf("assignment %+v", a)
			}
			rep.Instances = append(rep.Instances, master.InstanceStatus{InstanceID: a.InstanceID,
				PlacementGeneration: a.PlacementGeneration, Phase: instance.PhaseReady, Ready: true})
		}
		rep.Instances = append(rep.Instances, master.InstanceStatus{InstanceID: "leftover", PlacementGeneration: 1, Phase: instance.PhaseRunning})
		code, out := e.do(c, "POST", "/api/v1/nodes/"+name+"/instances", rep)
		if code != http.StatusOK || len(out["rejected"].([]any)) != 1 {
			t.Errorf("report %s = %d %v", name, code, out)
		}
	}
	if total != 2 {
		t.Fatalf("%d instances assigned, want 2", total)
	}
	e.m.Reconcile(time.Now())
	code, out := e.do(op, "GET", "/api/v1/operations/"+res.OperationID+"/result", nil)
	members := out["members"].([]any)
	if code != http.StatusOK || out["phase"] != "Succeeded" || members[0].(map[string]any)["reason"] != "2/2 ready" {
		t.Errorf("result = %d %v", code, out)
	}
	// A fenced worker gets nothing.
	e.m.Nodes.Fence("w1", nil, nil, time.Now())
	if code, _ := e.do(w1, "GET", "/api/v1/nodes/w1/assignments", nil); code != http.StatusForbidden {
		t.Errorf("fenced worker read assignments: %d", code)
	}
}

func TestDeployerRole(t *testing.T) {
	e := newEnv(t)
	ci := e.role("ci", ca.RoleDeployer)
	other := e.role("ci-2", ca.RoleDeployer)
	m1 := strings.Replace(webManifest, "IMAGE", "1", 1)
	code, body := e.apply(ci, m1, "k", "")
	var res ApplyResponse
	if json.Unmarshal(body, &res); code != http.StatusAccepted {
		t.Fatalf("deployer apply = %d %s", code, body)
	}
	if code, _ := e.do(ci, "GET", "/api/v1/operations/"+res.OperationID+"/result", nil); code != http.StatusOK {
		t.Errorf("deployer result = %d", code)
	}
	if _, out := e.do(ci, "GET", "/api/v1/operations/"+res.OperationID, nil); out["caller"] != "kontiner:deployers/ci" || out["ref"] != "web@1" {
		t.Errorf("operation audit fields = %v", out)
	}
	if code, _ := e.do(other, "POST", "/api/v1/operations/"+res.OperationID+"/abort", AbortRequest{}); code != http.StatusForbidden {
		t.Errorf("deployer aborted another's apply: %d", code)
	}
	if code, out := e.do(ci, "POST", "/api/v1/operations/"+res.OperationID+"/abort", AbortRequest{}); code != http.StatusOK {
		t.Errorf("deployer abort own = %d %v", code, out)
	}
	drain, _ := e.m.Operations.Create("drain-node", "node/w1", "")
	if code, _ := e.do(ci, "GET", "/api/v1/operations/"+drain.ID, nil); code != http.StatusNotFound {
		t.Errorf("deployer saw a non-apply operation: %d", code)
	}
	if code, _ := e.do(e.role("alice", ca.RoleOperator), "GET", "/api/v1/operations/"+drain.ID, nil); code != http.StatusOK {
		t.Errorf("operator cannot see operation: %d", code)
	}
	for _, p := range []struct{ method, path string }{{"GET", "/api/v1/nodes"}, {"POST", "/api/v1/enrollment-tokens"}, {"GET", "/metrics"}, {"POST", "/api/v1/nodes/w1/cordon"}} {
		if code, _ := e.do(ci, p.method, p.path, map[string]string{}); code != http.StatusForbidden {
			t.Errorf("deployer %s %s = %d", p.method, p.path, code)
		}
	}
}

func TestBoxStatusRollbackAndIngressAPI(t *testing.T) {
	e := newEnv(t)
	op := e.role("alice", ca.RoleOperator)
	w1 := e.joinLive("w1")
	syncWorker := func() {
		var list AssignmentList
		req, _ := http.NewRequest("GET", e.srv.URL+"/api/v1/nodes/w1/assignments", nil)
		r, err := w1.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		json.NewDecoder(r.Body).Decode(&list)
		r.Body.Close()
		rep := InstanceReport{FenceEpoch: list.FenceEpoch}
		for _, a := range list.Items {
			s := master.InstanceStatus{InstanceID: a.InstanceID, PlacementGeneration: a.PlacementGeneration, Phase: instance.PhaseReady, Ready: true}
			if a.Stop {
				s.Phase, s.Ready = instance.PhaseStopped, false
			}
			rep.Instances = append(rep.Instances, s)
		}
		e.do(w1, "POST", "/api/v1/nodes/w1/instances", rep)
	}
	run := func(m string) string {
		_, body := e.apply(op, m, "", "")
		var res ApplyResponse
		json.Unmarshal(body, &res)
		for i := 0; i < 10; i++ {
			e.m.Reconcile(time.Now())
			syncWorker()
		}
		e.m.Reconcile(time.Now())
		return res.OperationID
	}
	run(strings.Replace(webManifest, "IMAGE", "1", 1))
	run(strings.Replace(webManifest, "IMAGE", "2", 1))
	_, out := e.do(op, "GET", "/api/v1/boxes/web", nil)
	if out["revision"].(float64) != 2 || out["lastSucceededRevision"].(float64) != 2 || len(out["instances"].([]any)) != 2 {
		t.Fatalf("box status = %v", out)
	}
	code, out := e.do(op, "POST", "/api/v1/boxes/web/rollback", RollbackRequest{ToRevision: 1})
	if code != http.StatusAccepted || out["revision"].(float64) != 3 {
		t.Fatalf("rollback = %d %v", code, out)
	}
	if code, _ := e.do(op, "POST", "/api/v1/boxes/web/rollback", RollbackRequest{ToRevision: 1}); code != http.StatusConflict {
		t.Errorf("rollback while busy = %d", code)
	}
	// Ingress endpoints are for the ingress agent (a worker identity).
	if code, _ := e.do(op, "GET", "/api/v1/ingress/config", nil); code != http.StatusForbidden {
		t.Errorf("operator read ingress config: %d", code)
	}
	code, out = e.do(w1, "GET", "/api/v1/ingress/config", nil)
	if code != http.StatusOK {
		t.Fatalf("ingress config = %d %v", code, out)
	}
	gen := uint64(out["generation"].(float64))
	if code, _ := e.do(w1, "POST", "/api/v1/ingress/ack", IngressAck{Generation: gen + 1}); code != http.StatusConflict {
		t.Errorf("future ack = %d", code)
	}
	if code, out := e.do(w1, "POST", "/api/v1/ingress/ack", IngressAck{Generation: gen}); code != http.StatusOK || uint64(out["generation"].(float64)) != gen {
		t.Errorf("ack = %d %v", code, out)
	}
}

// A deployer certificate scoped to Boxes may apply, read, roll back, and see
// operations of those Boxes only.
func TestDeployerBoxScope(t *testing.T) {
	e := newEnv(t)
	scoped := func(name string, boxes ...string) *http.Client {
		c, k, err := e.m.CA.IssueClientFor(name, ca.RoleDeployer, 24*time.Hour, boxes...)
		if err != nil {
			t.Fatal(err)
		}
		return e.client(c, k)
	}
	web := scoped("ci-web", "web")
	api := scoped("ci-api", "api", "jobs")
	all := e.role("ci-all", ca.RoleDeployer)
	m1 := strings.Replace(webManifest, "IMAGE", "1", 1)

	if code, body := e.apply(api, m1, "", ""); code != http.StatusForbidden || !strings.Contains(string(body), "api, jobs") {
		t.Errorf("out-of-scope apply = %d %s", code, body)
	}
	if code, body := e.apply(api, m1, "", "?dryRun=true"); code != http.StatusForbidden {
		t.Errorf("out-of-scope dry run = %d %s", code, body)
	}
	code, body := e.apply(web, m1, "", "")
	var res ApplyResponse
	if json.Unmarshal(body, &res); code != http.StatusAccepted {
		t.Fatalf("in-scope apply = %d %s", code, body)
	}
	if code, _ := e.do(api, "GET", "/api/v1/operations/"+res.OperationID+"/result", nil); code != http.StatusNotFound {
		t.Errorf("out-of-scope operation visible: %d", code)
	}
	if code, _ := e.do(api, "GET", "/api/v1/boxes/web", nil); code != http.StatusForbidden {
		t.Errorf("out-of-scope get box = %d", code)
	}
	if code, _ := e.do(api, "POST", "/api/v1/boxes/web/rollback", RollbackRequest{}); code != http.StatusForbidden {
		t.Errorf("out-of-scope rollback = %d", code)
	}
	for _, c := range []*http.Client{web, all} {
		if code, _ := e.do(c, "GET", "/api/v1/operations/"+res.OperationID+"/result", nil); code != http.StatusOK {
			t.Errorf("in-scope operation = %d", code)
		}
		if code, _ := e.do(c, "GET", "/api/v1/boxes/web", nil); code != http.StatusOK {
			t.Errorf("in-scope get box = %d", code)
		}
	}
	// Scopes exist for deployers only.
	if _, _, err := e.m.CA.IssueClientFor("x", ca.RoleOperator, time.Hour, "web"); err == nil {
		t.Error("scoped operator issued")
	}
	if _, _, err := e.m.CA.IssueClientFor("x", ca.RoleDeployer, time.Hour, "Web_1"); err == nil {
		t.Error("invalid box name accepted")
	}
}
