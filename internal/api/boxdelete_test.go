package api

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
)

func TestDeleteBoxAPI(t *testing.T) {
	e := newEnv(t)
	e.joinLive("w1")
	op := e.role("alice", ca.RoleOperator)
	code, body := e.apply(op, strings.Replace(webManifest, "IMAGE", "1", 1), "", "")
	if code != http.StatusAccepted {
		t.Fatalf("apply: %d %s", code, body)
	}
	var applied ApplyResponse
	json.Unmarshal(body, &applied)
	// While the apply runs, the Box is busy.
	if code, _ := e.do(op, "DELETE", "/api/v1/boxes/web", nil); code != http.StatusConflict {
		t.Errorf("delete during apply: %d", code)
	}
	e.do(op, "POST", "/api/v1/operations/"+applied.OperationID+"/abort", AbortRequest{})
	for i := 0; i < 5; i++ {
		e.m.Reconcile(time.Now())
	}
	ci := e.role("ci", ca.RoleDeployer)
	if code, _ := e.do(ci, "DELETE", "/api/v1/boxes/web", nil); code != http.StatusForbidden {
		t.Errorf("deployer deleted: %d", code)
	}
	if code, out := e.do(op, "DELETE", "/api/v1/boxes/nope", nil); code != http.StatusNotFound {
		t.Errorf("unknown box: %d %v", code, out)
	}
	const at = "/api/v1/boxes/web/delete"
	if code, _ := e.do(ci, "POST", at, DeleteBoxRequest{IfRevision: 1}); code != http.StatusForbidden {
		t.Errorf("deployer deleted at a revision: %d", code)
	}
	for body, want := range map[any]int{DeleteBoxRequest{}: 400, DeleteBoxRequest{IfRevision: -1}: 400, struct {
		Revision int64 `json:"revision"`
	}{1}: 400, DeleteBoxRequest{IfRevision: 2}: 412} {
		if code, out := e.do(op, "POST", at, body); code != want {
			t.Errorf("delete with %+v: %d %v", body, code, out)
		}
	}
	if code, out := e.do(op, "GET", "/api/v1/boxes/web", nil); code != http.StatusOK {
		t.Fatalf("deleted: %d %v", code, out)
	}
	code, out := e.do(op, "POST", at, DeleteBoxRequest{IfRevision: 1})
	if code != http.StatusAccepted || out["box"] != "web" || out["operationId"] == nil {
		t.Fatalf("delete: %d %v", code, out)
	}
	id := out["operationId"].(string)
	if code, out := e.do(op, "GET", "/api/v1/boxes/web", nil); code != http.StatusNotFound {
		t.Errorf("box still served: %d %v", code, out)
	}
	if code, _ := e.do(op, "POST", "/api/v1/operations/"+id+"/abort", AbortRequest{}); code != http.StatusConflict {
		t.Errorf("abort of a delete: %d", code)
	}
	code, res := e.do(op, "GET", "/api/v1/operations/"+id+"/result", nil)
	raw, _ := json.Marshal(res)
	if code != http.StatusOK || res["box"] != "web" {
		t.Errorf("result: %d %s", code, raw)
	}
}
