package sdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/sdk"
)

func TestRollbackIfRevision(t *testing.T) {
	cl := startCluster(t)
	op := cl.client(t, "alice", ca.RoleOperator)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	wait := func(r *sdk.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if done, err := op.WaitOperation(ctx, r.OperationID, sdk.WaitOptions{PollInterval: 20 * time.Millisecond}); err != nil || done.Phase != sdk.PhaseSucceeded {
			t.Fatalf("wait %+v %v", done, err)
		}
	}
	for _, tag := range []string{"1.0", "2.0"} {
		wait(op.Apply(ctx, []byte(strings.Replace(shop, "TAG", tag, 1)), sdk.ApplyOptions{}))
	}
	if _, err := op.Rollback(ctx, "shop", 1, sdk.ActionOptions{IfRevision: 1}); !errors.Is(err, sdk.ErrPrecondition) || !errors.Is(err, sdk.ErrConflict) {
		t.Errorf("stale revision: %v", err)
	}
	if _, err := op.Rollback(ctx, "shop", 1, sdk.ActionOptions{IfRevision: -1}); !errors.Is(err, sdk.ErrInvalid) {
		t.Errorf("negative revision: %v", err)
	}
	if b, err := op.GetBox(ctx, "shop"); err != nil || b.Revision != 2 {
		t.Fatalf("after refused rollbacks: %+v %v", b, err)
	}
	wait(op.Rollback(ctx, "shop", 1, sdk.ActionOptions{IfRevision: 2}))
	wait(op.Rollback(ctx, "shop", 2, sdk.ActionOptions{})) // without a condition, as before
	if b, err := op.GetBox(ctx, "shop"); err != nil || b.Revision != 4 {
		t.Errorf("after two rollbacks: %+v %v", b, err)
	}
}

// A master from before IfRevision decodes strictly, so it refuses a
// conditional rollback instead of making it without the condition.
func TestRollbackOlderMaster(t *testing.T) {
	var bodies []string
	c, _ := scripted(t, func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		bodies = append(bodies, string(raw))
		dec := json.NewDecoder(strings.NewReader(string(raw)))
		dec.DisallowUnknownFields()
		var req struct {
			ToRevision int64 `json:"toRevision"`
		}
		w.Header().Set("Content-Type", "application/json")
		if err := dec.Decode(&req); err != nil {
			w.WriteHeader(http.StatusBadRequest)
			_ = json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": "invalid", "message": "invalid JSON body: " + err.Error()}})
			return
		}
		w.WriteHeader(http.StatusAccepted)
		io.WriteString(w, `{"operationId":"op-1","box":"shop","revision":3,"phase":"Pending","changed":true}`)
	})
	if _, err := c.Rollback(t.Context(), "shop", 1, sdk.ActionOptions{IfRevision: 2}); !errors.Is(err, sdk.ErrIncompatible) {
		t.Errorf("conditional: %v", err)
	}
	if _, err := c.Rollback(t.Context(), "shop", 1, sdk.ActionOptions{}); err != nil {
		t.Errorf("unconditional: %v", err)
	}
	if bodies[len(bodies)-1] != `{"toRevision":1}` {
		t.Errorf("unconditional body: %s", bodies[len(bodies)-1])
	}
	n := len(bodies)
	if _, err := c.RestartWorkload(t.Context(), "shop", "web", sdk.ActionOptions{IfRevision: 2}); err == nil || len(bodies) != n {
		t.Errorf("a restart ignored IfRevision: %v", err)
	}
}

func TestWorkloadPlugin(t *testing.T) {
	cl := startCluster(t)
	op := cl.client(t, "alice", ca.RoleOperator)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := cl.m.RegisterKind(master.KindDef{Kind: "Backup", Group: "backup.example.io", Version: "v1", Owner: "plugin-backup",
		Schema: json.RawMessage(`{"type":"object","properties":{"volume":{"type":"string"}}}`)}, time.Now()); err != nil {
		t.Fatal(err)
	}
	agent := manifest.WorkloadSpec{Image: "registry.lab.example/backup:1", Replicas: 1, Scaling: manifest.Scaling{Mode: "manual"},
		Resources: manifest.Resources{Requests: manifest.ResourceList{CPU: "10m", Memory: "16Mi"}}}
	if _, err := cl.m.RegisterPlugin(master.PluginDef{Name: "backup", Box: "plugin-backup", Version: "v0.1.0", Kinds: []string{"Backup"}, Agent: &agent}, time.Now()); err != nil {
		t.Fatal(err)
	}
	doc := strings.Replace(strings.Replace(shop, "TAG", "1.0", 1), "{kind: Workload, name: web}", "{kind: Workload, name: web}, {kind: Backup, name: nightly}", 1) +
		"---\napiVersion: backup.example.io/v1\nkind: Backup\nmetadata: {name: nightly}\nspec: {volume: data}\n"
	if _, err := op.Apply(ctx, []byte(doc), sdk.ApplyOptions{}); err != nil {
		t.Fatal(err)
	}
	for name, plugin := range map[string]string{"web": "", "backup-agent": "backup"} {
		if w, err := op.GetWorkload(ctx, "shop", name); err != nil || w.Plugin != plugin {
			t.Errorf("%s: %+v %v, want plugin %q", name, w, err, plugin)
		}
	}
	// The marker is only information: the master itself refuses.
	if _, err := op.Scale(ctx, "shop", "backup-agent", 2, sdk.PatchOptions{}); !errors.Is(err, sdk.ErrInvalid) {
		t.Errorf("scaling an agent: %v", err)
	}
}

// A master without plugin agents does not send the list.
func TestWorkloadPluginOlderMaster(t *testing.T) {
	c, _ := scripted(t, func(w http.ResponseWriter, r *http.Request) {
		io.WriteString(w, `{"name":"shop","revision":1,"bundle":{"workloads":[{"name":"web","spec":{"image":"x","replicas":1}}]}}`)
	})
	if w, err := c.GetWorkload(t.Context(), "shop", "web"); err != nil || w.Plugin != "" || w.Image != "x" {
		t.Errorf("%+v %v", w, err)
	}
}
