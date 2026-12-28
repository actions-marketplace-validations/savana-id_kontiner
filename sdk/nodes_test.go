package sdk_test

import (
	"errors"
	"testing"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/sdk"
)

func TestCordonNode(t *testing.T) {
	cl := startCluster(t)
	op, ci := cl.client(t, "alice", ca.RoleOperator), cl.client(t, "ci", ca.RoleDeployer)
	state := func(cordoned, draining bool) {
		t.Helper()
		nodes, err := op.ListNodes(t.Context())
		if err != nil || len(nodes) != 1 || nodes[0].Cordoned != cordoned || nodes[0].Draining != draining {
			t.Fatalf("nodes: %+v %v, want cordoned %v, draining %v", nodes, err, cordoned, draining)
		}
	}
	for _, call := range []func(*sdk.Client, string) (*sdk.Node, error){
		func(c *sdk.Client, n string) (*sdk.Node, error) { return c.CordonNode(t.Context(), n) },
		func(c *sdk.Client, n string) (*sdk.Node, error) { return c.UncordonNode(t.Context(), n) },
	} {
		if _, err := call(ci, "w1"); !errors.Is(err, sdk.ErrForbidden) {
			t.Errorf("a deployer: %v", err)
		}
		for _, name := range []string{"ghost", "w1/drain"} {
			if _, err := call(op, name); !errors.Is(err, sdk.ErrNotFound) {
				t.Errorf("node %q: %v", name, err)
			}
		}
	}
	state(false, false)
	for range 2 { // again is no error
		if n, err := op.CordonNode(t.Context(), "w1"); err != nil || n.Name != "w1" || !n.Cordoned || n.AgentVersion == "" {
			t.Fatalf("cordon: %+v %v", n, err)
		}
		state(true, false)
	}
	if _, err := cl.m.Nodes.SetDrain("w1", true); err != nil {
		t.Fatal(err)
	}
	state(true, true)
	for range 2 {
		if n, err := op.UncordonNode(t.Context(), "w1"); err != nil || n.Name != "w1" || n.Cordoned || n.Draining {
			t.Fatalf("uncordon: %+v %v", n, err)
		}
		state(false, false)
	}
}
