package sdk_test

import (
	"context"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/sdk"
)

func TestGetManifest(t *testing.T) {
	cl := startCluster(t)
	op := cl.client(t, "alice", ca.RoleOperator)
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	if _, err := op.GetManifest(ctx, "shop"); !errors.Is(err, sdk.ErrNotFound) || errors.Is(err, sdk.ErrIncompatible) {
		t.Errorf("no such Box: %v", err)
	}
	doc := strings.Replace(shop, "TAG", "1.0", 1)
	r, err := op.Apply(ctx, []byte(doc), sdk.ApplyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := op.WaitOperation(ctx, r.OperationID, sdk.WaitOptions{PollInterval: 20 * time.Millisecond}); err != nil {
		t.Fatal(err)
	}
	if r, err = op.PatchWorkload(ctx, "shop", "web", map[string]any{"secretEnvFrom": []any{map[string]any{"ref": "keys"}},
		"env": []any{map[string]any{"name": "MODE", "value": "on"}}}, sdk.PatchOptions{}); err != nil {
		t.Fatal(err)
	}
	m, err := op.GetManifest(ctx, "shop")
	if err != nil || m.Box != "shop" || m.Revision != 2 || !strings.Contains(m.Manifest, "ref: keys") {
		t.Fatalf("%+v %v", m, err)
	}
	// As it is, it changes nothing; edited, only what was edited.
	if p, err := op.PreviewApply(ctx, []byte(m.Manifest)); err != nil || p.Changed || len(p.Changes) != 0 || p.Revision != m.Revision {
		t.Errorf("%+v %v", p, err)
	}
	edited := strings.Replace(m.Manifest, "value: \"on\"", "value: \"off\"", 1)
	if p, err := op.PreviewApply(ctx, []byte(edited)); err != nil || !p.Changed || len(p.Changes) != 1 || len(p.Changes[0].Fields) != 1 || p.Changes[0].Fields[0].Name != "env" {
		t.Errorf("%+v %v\n%s", p, err, edited)
	}
	if _, err := cl.scoped(t, "blog").GetManifest(ctx, "shop"); !errors.Is(err, sdk.ErrForbidden) {
		t.Errorf("a deployer of another Box: %v", err)
	}
}

func TestGetManifestOldMaster(t *testing.T) {
	c, _ := scripted(t, http.NotFound)
	if _, err := c.GetManifest(context.Background(), "shop"); !errors.Is(err, sdk.ErrIncompatible) {
		t.Error(err)
	}
}
