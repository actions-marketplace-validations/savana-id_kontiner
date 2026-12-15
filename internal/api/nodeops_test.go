package api

import (
	"net/http"
	"testing"

	"github.com/savana-id/kontiner/internal/ca"
)

func TestNodeOperationsAPI(t *testing.T) {
	e := newEnv(t)
	w1 := e.join("w1")
	e.join("w2")
	op := e.role("alice", ca.RoleOperator)
	for _, p := range []string{"drain", "fence", "unfence"} {
		if code, out := e.do(w1, "POST", "/api/v1/nodes/w2/"+p, UnfenceRequest{}); code != http.StatusForbidden {
			t.Errorf("worker %s: %d %v", p, code, out)
		}
	}
	if code, _ := e.do(w1, "POST", "/api/v1/restore-hold/release", ReleaseRequest{}); code != http.StatusForbidden {
		t.Errorf("worker releases the hold: %d", code)
	}

	code, out := e.do(op, "POST", "/api/v1/nodes/w1/drain", nil)
	if code != http.StatusOK || out["draining"] != true || out["done"] != true {
		t.Fatalf("drain: %d %v", code, out)
	}
	if code, out = e.do(op, "GET", "/api/v1/nodes/w1/drain", nil); code != http.StatusOK || out["node"] != "w1" {
		t.Errorf("drain status: %d %v", code, out)
	}

	code, out = e.do(op, "POST", "/api/v1/nodes/w2/fence", nil)
	if code != http.StatusOK || out["fenced"] != true {
		t.Fatalf("fence: %d %v", code, out)
	}
	if code, out = e.do(op, "POST", "/api/v1/nodes/w2/unfence", UnfenceRequest{Method: "maybe", All: true}); code != http.StatusConflict {
		t.Errorf("unfence with an unknown method: %d %v", code, out)
	}
	code, out = e.do(op, "POST", "/api/v1/nodes/w2/unfence", UnfenceRequest{Method: "power", All: true})
	if code != http.StatusOK || out["fenced"] != false || out["cordoned"] != true {
		t.Errorf("unfence: %d %v", code, out)
	}

	if code, out = e.do(op, "GET", "/api/v1/restore-hold", nil); code != http.StatusOK || out["active"] != false {
		t.Errorf("hold without a restore: %d %v", code, out)
	}
	if code, out = e.do(op, "POST", "/api/v1/restore-hold/release", ReleaseRequest{}); code != http.StatusOK {
		t.Errorf("release without a hold: %d %v", code, out)
	}
}
