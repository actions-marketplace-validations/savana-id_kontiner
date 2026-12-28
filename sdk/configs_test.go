package sdk_test

import (
	"context"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/sdk"
)

func (c *cluster_) scoped(t *testing.T, boxes ...string) *sdk.Client {
	t.Helper()
	cert, key, err := c.m.CA.IssueClientFor("scoped", ca.RoleDeployer, time.Hour, boxes...)
	if err != nil {
		t.Fatal(err)
	}
	cl, err := sdk.New(sdk.Config{Server: c.server, CACertPEM: c.caPEM, CertPEM: cert, KeyPEM: key})
	if err != nil {
		t.Fatal(err)
	}
	return cl
}

func TestConfigs(t *testing.T) {
	cl := startCluster(t)
	op, other := cl.client(t, "alice", ca.RoleOperator), cl.scoped(t, "billing")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()

	if l, err := op.ListConfigs(ctx); err != nil || len(l) != 0 {
		t.Errorf("no Configs: %+v %v", l, err)
	}
	if _, err := op.GetConfig(ctx, "shop", "settings"); !errors.Is(err, sdk.ErrNotFound) {
		t.Errorf("get: %v", err)
	}
	ch, err := op.SetConfig(ctx, "shop", "settings", map[string]string{"MODE": "slow", "app.ini": "a = 1\n"})
	if err != nil || ch.Rollout != nil || len(ch.Workloads) != 0 || !slices.Equal(ch.Config.Keys, []string{"MODE", "app.ini"}) {
		t.Fatalf("set an unused one: %+v %v", ch, err)
	}
	wait := func(r *sdk.Result) {
		t.Helper()
		if done, err := op.WaitOperation(ctx, r.OperationID, sdk.WaitOptions{PollInterval: 20 * time.Millisecond}); err != nil || done.Phase != sdk.PhaseSucceeded {
			t.Fatalf("wait: %+v %v", done, err)
		}
	}
	res, err := op.Apply(ctx, []byte(strings.Replace(shop, "TAG", "1.0", 1)+"  configs: [{ref: settings, mountPath: /etc/shop}]\n"), sdk.ApplyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	wait(res)
	if wl, err := op.GetWorkload(ctx, "shop", "web"); err != nil || !slices.Equal(wl.Configs, []string{"settings"}) {
		t.Errorf("the workload's Configs: %+v %v", wl, err)
	}

	want := map[string]string{"app.ini": "a = 2\n", "empty": ""}
	ch, err = op.SetConfig(ctx, "shop", "settings", want)
	if err != nil || ch.Rollout == nil || ch.Rollout.Revision != 2 || !slices.Equal(ch.Workloads, []string{"web"}) {
		t.Fatalf("set: %+v %v", ch, err)
	}
	wait(ch.Rollout)
	cfg, err := op.GetConfig(ctx, "shop", "settings")
	if err != nil || cfg.Name != "settings" || !reflect.DeepEqual(cfg.Data, want) || cfg.UpdatedAt.IsZero() {
		t.Errorf("get: %+v %v", cfg, err)
	}
	if l, err := op.ListConfigs(ctx); err != nil || len(l) != 1 || l[0].Box != "shop" || !slices.Equal(l[0].Keys, []string{"app.ini", "empty"}) {
		t.Errorf("list: %+v %v", l, err)
	}

	// Another Box's deployer gets nothing, and changes nothing.
	if l, err := other.ListConfigs(ctx); err != nil || len(l) != 0 {
		t.Errorf("list of another Box: %+v %v", l, err)
	}
	_, get := other.GetConfig(ctx, "shop", "settings")
	_, set := other.SetConfig(ctx, "shop", "settings", want)
	for _, err := range []error{get, set, other.DeleteConfig(ctx, "shop", "settings")} {
		if !errors.Is(err, sdk.ErrForbidden) {
			t.Errorf("another Box's deployer: %v", err)
		}
	}

	if _, err := op.SetConfig(ctx, "shop", "settings", map[string]string{"../x": ""}); !errors.Is(err, sdk.ErrInvalid) {
		t.Errorf("a bad key: %v", err)
	}
	if err := op.DeleteConfig(ctx, "shop", "settings"); !errors.Is(err, sdk.ErrConflict) {
		t.Errorf("delete one in use: %v", err)
	}
	res, err = op.Apply(ctx, []byte(strings.Replace(shop, "TAG", "1.0", 1)), sdk.ApplyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	wait(res)
	for range 2 { // the second finds none
		if err := op.DeleteConfig(ctx, "shop", "settings"); err != nil {
			t.Errorf("delete: %v", err)
		}
	}
	if _, err := op.GetConfig(ctx, "shop", "settings"); !errors.Is(err, sdk.ErrNotFound) {
		t.Errorf("get after delete: %v", err)
	}
}
