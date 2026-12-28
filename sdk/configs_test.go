package sdk_test

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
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

func TestConfigAt(t *testing.T) {
	cl := startCluster(t)
	op, other := cl.client(t, "alice", ca.RoleOperator), cl.scoped(t, "billing")
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	data := func(v string) map[string]string { return map[string]string{"MODE": v} }
	at := func() string {
		t.Helper()
		cfg, err := op.GetConfig(ctx, "shop", "settings")
		if err != nil || cfg.Version == "" {
			t.Fatalf("get: %+v %v", cfg, err)
		}
		return cfg.Version
	}
	stale := func(what string, err error) {
		t.Helper()
		if !errors.Is(err, sdk.ErrPrecondition) {
			t.Errorf("%s: %v", what, err)
		}
	}

	if _, err := op.SetConfigAt(ctx, "shop", "settings", "1-1", data("x")); !errors.Is(err, sdk.ErrPrecondition) {
		t.Errorf("a version of no Config: %v", err)
	}
	if _, err := op.GetConfig(ctx, "shop", "settings"); !errors.Is(err, sdk.ErrNotFound) {
		t.Errorf("the refused one was stored: %v", err)
	}
	ch, err := op.SetConfigAt(ctx, "shop", "settings", "", data("a"))
	if err != nil || ch.Config.Version != at() {
		t.Fatalf("new: %+v %v", ch, err)
	}
	first := at()
	_, err = op.SetConfigAt(ctx, "shop", "settings", "", data("b"))
	stale("new, but there is one", err)
	if ch, err = op.SetConfigAt(ctx, "shop", "settings", first, data("b")); err != nil || ch.Config.Version == first || ch.Config.Version != at() {
		t.Fatalf("set: %+v %v", ch, err)
	}
	second := at()
	_, err = op.SetConfigAt(ctx, "shop", "settings", first, data("c"))
	stale("an earlier version", err)
	stale("delete an earlier version", op.DeleteConfigAt(ctx, "shop", "settings", first))
	if ch, err := op.SetConfigAt(ctx, "shop", "settings", first, data("b")); err != nil || ch.Config.Version != second {
		t.Errorf("sent again: %+v %v", ch, err)
	}
	if cfg, err := op.GetConfig(ctx, "shop", "settings"); err != nil || cfg.Data["MODE"] != "b" || cfg.Version != second {
		t.Errorf("a refused change was stored: %+v %v", cfg, err)
	}
	if l, err := op.ListConfigs(ctx); err != nil || len(l) != 1 || l[0].Version != second {
		t.Errorf("list: %+v %v", l, err)
	}

	// Deleted and made again with the same contents is not the same Config.
	for range 2 { // the second finds none
		if err := op.DeleteConfigAt(ctx, "shop", "settings", second); err != nil {
			t.Errorf("delete: %v", err)
		}
	}
	_, err = op.SetConfigAt(ctx, "shop", "settings", second, data("c"))
	stale("set a deleted one", err)
	if _, err := op.SetConfig(ctx, "shop", "settings", data("b")); err != nil { // as older clients do
		t.Fatal(err)
	}
	_, err = op.SetConfigAt(ctx, "shop", "settings", second, data("c"))
	stale("set one that was made again", err)
	stale("delete one that was made again", op.DeleteConfigAt(ctx, "shop", "settings", second))

	// Of writers at the same time one wins, and the others are told.
	for range 10 {
		v, won := at(), make(chan string, 8)
		var wg sync.WaitGroup
		for i := range 8 {
			wg.Go(func() {
				mine := fmt.Sprint(v, i)
				if _, err := op.SetConfigAt(ctx, "shop", "settings", v, data(mine)); err == nil {
					won <- mine
				} else {
					stale("a writer that lost", err)
				}
			})
		}
		wg.Wait()
		close(won)
		if cfg, err := op.GetConfig(ctx, "shop", "settings"); err != nil || len(won) != 1 || cfg.Data["MODE"] != <-won {
			t.Fatalf("%d writers won: %+v %v", len(won), cfg, err)
		}
	}

	_, err = other.SetConfigAt(ctx, "shop", "settings", at(), data("c"))
	for _, err := range []error{err, other.DeleteConfigAt(ctx, "shop", "settings", at())} {
		if !errors.Is(err, sdk.ErrForbidden) {
			t.Errorf("another Box's deployer: %v", err)
		}
	}

	// A refused change rolls nothing out, and one in use stays.
	res, err := op.Apply(ctx, []byte(strings.Replace(shop, "TAG", "1.0", 1)+"  configs: [{ref: settings, mountPath: /etc/shop}]\n"), sdk.ApplyOptions{})
	if err != nil {
		t.Fatal(err)
	}
	if done, err := op.WaitOperation(ctx, res.OperationID, sdk.WaitOptions{PollInterval: 20 * time.Millisecond}); err != nil || done.Phase != sdk.PhaseSucceeded {
		t.Fatalf("wait: %+v %v", done, err)
	}
	_, err = op.SetConfigAt(ctx, "shop", "settings", first, data("c"))
	stale("an earlier version, in use", err)
	if b, err := op.GetBox(ctx, "shop"); err != nil || b.Revision != 1 {
		t.Errorf("the refused change made a revision: %+v %v", b, err)
	}
	if err := op.DeleteConfigAt(ctx, "shop", "settings", at()); !errors.Is(err, sdk.ErrConflict) || errors.Is(err, sdk.ErrPrecondition) {
		t.Errorf("delete one in use: %v", err)
	}
	if ch, err := op.SetConfigAt(ctx, "shop", "settings", at(), data("c")); err != nil || ch.Rollout == nil || ch.Rollout.Revision != 2 {
		t.Errorf("set one in use: %+v %v", ch, err)
	}
}

// A master from before versions refuses both calls and changes nothing.
func TestConfigAtOldMaster(t *testing.T) {
	var changed atomic.Bool
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/boxes/{name}/configs/{config}", func(w http.ResponseWriter, _ *http.Request) {
		io.WriteString(w, `{"name":"settings","data":{"MODE":"a"},"updatedAt":"2026-01-02T03:04:05Z"}`)
	})
	mux.HandleFunc("PUT /api/v1/boxes/{name}/configs/{config}", func(w http.ResponseWriter, r *http.Request) {
		var u struct {
			Data          map[string]string
			Source        string
			SourceVersion uint64
		}
		dec := json.NewDecoder(r.Body)
		dec.DisallowUnknownFields()
		if err := dec.Decode(&u); err != nil {
			w.WriteHeader(400)
			json.NewEncoder(w).Encode(map[string]any{"error": map[string]string{"code": "invalid", "message": "invalid JSON body: " + err.Error()}})
			return
		}
		changed.Store(true)
		io.WriteString(w, `{"config":{"name":"settings"}}`)
	})
	mux.HandleFunc("DELETE /api/v1/boxes/{name}/configs/{config}", func(w http.ResponseWriter, _ *http.Request) {
		changed.Store(true)
		w.WriteHeader(204)
	})
	srv := httptest.NewTLSServer(mux)
	defer srv.Close()
	c, err := sdk.New(sdk.Config{Server: srv.URL, TLSConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig})
	if err != nil {
		t.Fatal(err)
	}
	cfg, err := c.GetConfig(t.Context(), "shop", "settings")
	if err != nil || cfg.Version != "" {
		t.Fatalf("get: %+v %v", cfg, err)
	}
	for _, version := range []string{"", "4-1"} {
		_, err := c.SetConfigAt(t.Context(), "shop", "settings", version, cfg.Data)
		for _, err := range []error{err, c.DeleteConfigAt(t.Context(), "shop", "settings", version)} {
			if !errors.Is(err, sdk.ErrIncompatible) {
				t.Errorf("version %q: %v", version, err)
			}
		}
	}
	if changed.Load() {
		t.Error("the Config was changed")
	}
	if _, err := c.SetConfig(t.Context(), "shop", "settings", cfg.Data); err != nil || !changed.Load() {
		t.Errorf("without a version: %v", err)
	}
}
