package sdk_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/sdk"
)

func TestDeleteBoxIfRevision(t *testing.T) {
	cl := startCluster(t)
	op, ci := cl.client(t, "alice", ca.RoleOperator), cl.client(t, "ci", ca.RoleDeployer)
	ctx, cancel := context.WithTimeout(context.Background(), 45*time.Second)
	defer cancel()
	wait := func(r *sdk.Result, err error) {
		t.Helper()
		if err == nil {
			r, err = op.WaitOperation(ctx, r.OperationID, sdk.WaitOptions{PollInterval: 20 * time.Millisecond})
		}
		if err != nil || r.Phase != sdk.PhaseSucceeded {
			t.Fatalf("%+v %v", r, err)
		}
	}
	apply := func(tag string) {
		t.Helper()
		wait(op.Apply(ctx, []byte(strings.Replace(shop, "TAG", tag, 1)), sdk.ApplyOptions{}))
	}
	if _, err := op.SetConfig(ctx, "shop", "settings", map[string]string{"MODE": "a"}); err != nil {
		t.Fatal(err)
	}
	if _, _, err := cl.m.CreateVolume("data", "w1", "test", time.Now()); err != nil {
		t.Fatal(err)
	}
	apply("1")
	apply("2")
	for _, revision := range []int64{1, 3} {
		if _, err := op.DeleteBox(ctx, "shop", sdk.ActionOptions{IfRevision: revision}); !errors.Is(err, sdk.ErrPrecondition) || !errors.Is(err, sdk.ErrConflict) {
			t.Errorf("at revision %d: %v", revision, err)
		}
	}
	// Programs can ask this way whether the master knows the condition: it
	// never deletes.
	if _, err := op.DeleteBox(ctx, "shop", sdk.ActionOptions{IfRevision: -1}); !errors.Is(err, sdk.ErrInvalid) {
		t.Errorf("at revision -1: %v", err)
	}
	if _, err := ci.DeleteBox(ctx, "shop", sdk.ActionOptions{IfRevision: 2}); !errors.Is(err, sdk.ErrForbidden) {
		t.Errorf("a deployer: %v", err)
	}
	if _, err := op.DeleteBox(ctx, "ghost", sdk.ActionOptions{IfRevision: 1}); !errors.Is(err, sdk.ErrNotFound) || errors.Is(err, sdk.ErrIncompatible) {
		t.Errorf("no such Box: %v", err)
	}
	if b, err := op.GetBox(ctx, "shop"); err != nil || b.Revision != 2 || b.LastOperationPhase != sdk.PhaseSucceeded || len(b.Instances) != 2 {
		t.Fatalf("the Box: %+v %v", b, err)
	}
	wait(op.DeleteBox(ctx, "shop", sdk.ActionOptions{IfRevision: 2}))
	if _, err := op.GetBox(ctx, "shop"); !errors.Is(err, sdk.ErrNotFound) {
		t.Errorf("not deleted: %v", err)
	}
	if c, err := op.GetConfig(ctx, "shop", "settings"); err != nil || c.Data["MODE"] != "a" {
		t.Errorf("the Config: %+v %v", c, err)
	}
	if v, err := op.ListVolumes(ctx); err != nil || len(v) != 1 || v[0].Name != "data" {
		t.Errorf("the volume: %+v %v", v, err)
	}
	apply("2") // the same again
	if _, err := op.DeleteBox(ctx, "shop", sdk.ActionOptions{IfRevision: 2}); !errors.Is(err, sdk.ErrPrecondition) {
		t.Errorf("a Box made again: %v", err)
	}
	if b, err := op.GetBox(ctx, "shop"); err != nil || b.Revision != 3 {
		t.Errorf("the Box made again: %+v %v", b, err)
	}
}

// A master from before the condition has no such route, and deletes nothing.
func TestDeleteBoxOlderMaster(t *testing.T) {
	deleted := 0
	mux := http.NewServeMux()
	mux.HandleFunc("DELETE /api/v1/boxes/{name}", func(w http.ResponseWriter, _ *http.Request) {
		deleted++
		w.WriteHeader(http.StatusAccepted)
		io.WriteString(w, `{"operationId":"op-1","box":"shop","phase":"Running","changed":true}`)
	})
	mux.HandleFunc("GET /api/v1/boxes/{name}/delete", func(http.ResponseWriter, *http.Request) {}) // 405 for "odd"
	c, _ := scripted(t, func(w http.ResponseWriter, r *http.Request) {
		if strings.Contains(r.URL.Path, "/shop/") {
			http.NotFound(w, r)
			return
		}
		mux.ServeHTTP(w, r)
	})
	for _, box := range []string{"shop", "odd"} {
		if _, err := c.DeleteBox(t.Context(), box, sdk.ActionOptions{IfRevision: 2}); !errors.Is(err, sdk.ErrIncompatible) || deleted != 0 {
			t.Errorf("%s with the condition: %v, %d deleted", box, err, deleted)
		}
	}
	if _, err := c.DeleteBox(t.Context(), "shop", sdk.ActionOptions{}); err != nil || deleted != 1 {
		t.Errorf("without: %v, %d deleted", err, deleted)
	}
}
