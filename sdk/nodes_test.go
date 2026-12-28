package sdk_test

import (
	"errors"
	"net/http"
	"net/http/httptest"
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

func TestDrainNode(t *testing.T) {
	cl := startCluster(t)
	ctx := t.Context()
	op, ci := cl.client(t, "alice", ca.RoleOperator), cl.client(t, "ci", ca.RoleDeployer)
	res, err := op.Apply(ctx, []byte(shop), sdk.ApplyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if res, err = op.WaitOperation(ctx, res.OperationID, sdk.WaitOptions{}); err != nil || res.Phase != sdk.PhaseSucceeded {
		t.Fatalf("%+v %v", res, err)
	}
	if _, err := ci.PreviewDrain(ctx, "w1"); !errors.Is(err, sdk.ErrForbidden) {
		t.Errorf("preview as a deployer: %v", err)
	}
	for _, o := range []sdk.DrainOptions{{}, {IfVersion: "x"}} {
		if _, err := ci.DrainNode(ctx, "w1", o); !errors.Is(err, sdk.ErrForbidden) {
			t.Errorf("drain as a deployer: %v", err)
		}
		if _, err := op.DrainNode(ctx, "ghost", o); !errors.Is(err, sdk.ErrNotFound) {
			t.Errorf("drain of no node: %v", err)
		}
	}
	if _, err := op.PreviewDrain(ctx, "ghost"); !errors.Is(err, sdk.ErrNotFound) {
		t.Errorf("preview of no node: %v", err)
	}
	if _, err := op.DrainNode(ctx, "w1", sdk.DrainOptions{IfVersion: "x"}); !errors.Is(err, sdk.ErrPrecondition) {
		t.Errorf("drain at another version: %v", err)
	}
	p, err := op.PreviewDrain(ctx, "w1")
	if err != nil || p.Node != "w1" || p.Version == "" || p.Draining || len(p.Workloads) == 0 {
		t.Fatalf("preview: %+v %v", p, err)
	}
	// It is the only node.
	if w := p.Workloads[0]; w.Box != "shop" || w.Ready == 0 || w.MinReady != w.Ready || w.Instances[0].Outcome != sdk.DrainStays || w.Reason == "" {
		t.Errorf("workload: %+v", w)
	}
	if st, err := op.GetDrain(ctx, "w1"); err != nil || st.Draining {
		t.Errorf("draining after a preview: %+v %v", st, err)
	}
	st, err := op.DrainNode(ctx, "w1", sdk.DrainOptions{IfVersion: p.Version})
	if err != nil || !st.Draining || st.Done || len(st.Operations) != 1 {
		t.Fatalf("drain: %+v %v", st, err)
	}
	if _, err := op.DrainNode(ctx, "w1", sdk.DrainOptions{IfVersion: p.Version}); !errors.Is(err, sdk.ErrConflict) || errors.Is(err, sdk.ErrPrecondition) {
		t.Errorf("drain while the Box changes: %v", err)
	}
	if n, err := op.UncordonNode(ctx, "w1"); err != nil || n.Draining {
		t.Errorf("uncordon: %+v %v", n, err)
	}
}

// An older master has no such routes, and must not drain without the condition.
func TestDrainNodeOldMaster(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/nodes/{name}/drain", func(http.ResponseWriter, *http.Request) {})
	mux.HandleFunc("POST /api/v1/nodes/{name}/drain", func(http.ResponseWriter, *http.Request) { t.Error("the node was drained") })
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()
	c, err := sdk.New(sdk.Config{Server: srv.URL, TLSConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := c.PreviewDrain(t.Context(), "w1"); !errors.Is(err, sdk.ErrIncompatible) {
		t.Errorf("preview: %v", err)
	}
	if _, err := c.DrainNode(t.Context(), "w1", sdk.DrainOptions{IfVersion: "x"}); !errors.Is(err, sdk.ErrIncompatible) {
		t.Errorf("drain: %v", err)
	}
}

// A lost reply is not retried: the drain may have started.
func TestDrainNodeIsSentOnce(t *testing.T) {
	calls := 0
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		panic(http.ErrAbortHandler)
	}))
	defer srv.Close()
	c, err := sdk.New(sdk.Config{Server: srv.URL, TLSConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig})
	if err != nil {
		t.Fatal(err)
	}
	var te *sdk.TransportError
	if _, err := c.DrainNode(t.Context(), "w1", sdk.DrainOptions{IfVersion: "x"}); !errors.As(err, &te) || calls != 1 {
		t.Errorf("%d calls, %v", calls, err)
	}
}
