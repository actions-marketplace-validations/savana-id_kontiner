package api

import (
	"net/http"
	"testing"

	"github.com/savana-id/kontiner/internal/ca"
)

// Only operators may exec, and requests are checked before any worker is
// asked.
func TestExecValidation(t *testing.T) {
	e := newEnv(t)
	op := e.role("alice", ca.RoleOperator)
	ci := e.role("ci", ca.RoleDeployer)
	mon := e.role("prom", ca.RoleMonitoring)
	body := ExecRequest{Instance: "web-web-1", Command: []string{"true"}}
	for name, c := range map[string]*http.Client{"deployer": ci, "monitoring": mon} {
		if code, _ := e.do(c, "POST", "/api/v1/exec", body); code != http.StatusForbidden {
			t.Errorf("%s: %d", name, code)
		}
	}
	for _, tc := range []struct {
		name string
		req  ExecRequest
		code int
	}{
		{"no instance", ExecRequest{Command: []string{"true"}}, http.StatusBadRequest},
		{"no command", ExecRequest{Instance: "web-web-1"}, http.StatusBadRequest},
		{"empty command", ExecRequest{Instance: "web-web-1", Command: []string{""}}, http.StatusBadRequest},
		{"NUL", ExecRequest{Instance: "web-web-1", Command: []string{"a\x00b"}}, http.StatusBadRequest},
		{"timeout", ExecRequest{Instance: "web-web-1", Command: []string{"true"}, TimeoutSeconds: 601}, http.StatusBadRequest},
		{"negative timeout", ExecRequest{Instance: "web-web-1", Command: []string{"true"}, TimeoutSeconds: -1}, http.StatusBadRequest},
		{"unknown instance", body, http.StatusNotFound},
	} {
		if code, out := e.do(op, "POST", "/api/v1/exec", tc.req); code != tc.code {
			t.Errorf("%s: %d %v", tc.name, code, out)
		}
	}
}
