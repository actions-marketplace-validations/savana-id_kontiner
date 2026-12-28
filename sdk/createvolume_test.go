package sdk_test

import (
	"errors"
	"io"
	"net/http"
	"sync"
	"testing"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/sdk"
)

func TestCreateVolume(t *testing.T) {
	cl := startCluster(t)
	op, ctx := cl.client(t, "alice", ca.RoleOperator), t.Context()
	if err := cl.m.Nodes.Register(cluster.Node{Name: "w2", Arch: "amd64"}); err != nil {
		t.Fatal(err)
	}
	first, err := op.CreateVolume(ctx, "data", "w1")
	if err != nil || first.Name != "data" || first.Node != "w1" || first.CreatedBy == "" || first.CreatedAt.IsZero() {
		t.Fatalf("%+v %v", first, err)
	}
	if again, err := op.CreateVolume(ctx, "data", "w1"); err != nil || *again != *first {
		t.Errorf("again: %+v %v", again, err)
	}
	for _, c := range []struct {
		name, node string
		want       error
	}{{"data", "w2", sdk.ErrConflict},
		{"other", "nowhere", sdk.ErrNotFound}, {"../etc", "w1", sdk.ErrInvalid}, {"", "w1", sdk.ErrInvalid}} {
		if _, err := op.CreateVolume(ctx, c.name, c.node); !errors.Is(err, c.want) {
			t.Errorf("%q on %s: %v", c.name, c.node, err)
		}
	}
	if _, err := cl.client(t, "bot", ca.RoleDeployer).CreateVolume(ctx, "other", "w1"); !errors.Is(err, sdk.ErrForbidden) {
		t.Errorf("a deployer: %v", err)
	}
	if v, err := op.ListVolumes(ctx); err != nil || len(v) != 1 || v[0].RequestedOn != "w1" || v[0].Status != sdk.VolumeCreating {
		t.Errorf("volumes = %+v %v", v, err)
	}
}

// The same request is safe to send again, so a lost reply is retried. An
// answer of the master is not.
func TestCreateVolumeFailures(t *testing.T) {
	for _, c := range []struct {
		name  string
		lost  int // replies that get lost first
		code  int
		reply string
		sent  int
		want  func(error) bool
	}{
		{"a lost reply", 1, 200, `{"name":"data","node":"w1"}`, 2, func(err error) bool { return err == nil }},
		{"no reply", 9, 200, "", 3, func(err error) bool { var down *sdk.TransportError; return errors.As(err, &down) }},
		{"another node has it", 0, 409, `{"error":{"code":"conflict","message":"x"}}`, 1, func(err error) bool { return errors.Is(err, sdk.ErrConflict) }},
		{"a broken master", 0, 500, `oops`, 1, func(err error) bool { var e *sdk.APIError; return errors.As(err, &e) && e.Status == 500 }},
	} {
		t.Run(c.name, func(t *testing.T) {
			var mu sync.Mutex
			var got []string
			cl, _ := scripted(t, func(w http.ResponseWriter, r *http.Request) {
				b, _ := io.ReadAll(r.Body)
				mu.Lock()
				got = append(got, r.Method+" "+r.URL.Path+" "+string(b))
				n := len(got)
				mu.Unlock()
				if n <= c.lost {
					conn, _, _ := w.(http.Hijacker).Hijack()
					conn.Close()
					return
				}
				w.WriteHeader(c.code)
				io.WriteString(w, c.reply)
			})
			v, err := cl.CreateVolume(t.Context(), "data", "w1")
			if !c.want(err) || (err == nil) != (v != nil) {
				t.Errorf("%+v %v", v, err)
			}
			mu.Lock()
			defer mu.Unlock()
			if len(got) != c.sent {
				t.Errorf("sent %d times", len(got))
			}
			for _, g := range got {
				if g != `POST /api/v1/volumes {"name":"data","node":"w1"}` {
					t.Error(g)
				}
			}
		})
	}
}
