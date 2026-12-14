package api

import (
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
)

func TestResourceListsScoped(t *testing.T) {
	e := newEnv(t)
	e.joinLive("w1")
	op := e.role("alice", ca.RoleOperator)
	for _, name := range []string{"web", "api"} {
		doc := strings.ReplaceAll(strings.Replace(webManifest, "IMAGE", "1", 1), "web", name)
		if code, body := e.apply(op, doc, "", ""); code != http.StatusAccepted {
			t.Fatalf("apply %s: %d %s", name, code, body)
		}
	}
	e.m.Reconcile(time.Now())
	cert, key, _ := e.m.CA.IssueClientFor("ci", ca.RoleDeployer, time.Hour, "web")
	ci := e.client(cert, key)
	count := func(c *http.Client, path string) (int, int) {
		code, out := e.do(c, "GET", path, nil)
		items, _ := out["items"].([]any)
		return code, len(items)
	}
	for path, want := range map[string][2]int{ // operator, deployer limited to web
		"/api/v1/workloads":  {2, 1},
		"/api/v1/instances":  {4, 2},
		"/api/v1/operations": {2, 1},
		"/api/v1/services":   {0, 0},
		"/api/v1/ingresses":  {0, 0},
		"/api/v1/volumes":    {0, 0},
	} {
		if code, n := count(op, path); code != 200 || n != want[0] {
			t.Errorf("operator %s: %d, %d items, want %d", path, code, n, want[0])
		}
		if code, n := count(ci, path); code != 200 || n != want[1] {
			t.Errorf("deployer %s: %d, %d items, want %d", path, code, n, want[1])
		}
	}
	if code, _ := e.do(e.join("w2"), "GET", "/api/v1/workloads", nil); code != http.StatusForbidden {
		t.Errorf("worker listed workloads: %d", code)
	}
}
