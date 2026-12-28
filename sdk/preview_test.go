package sdk_test

import (
	"context"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"reflect"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/sdk"
)

func TestPreviewApply(t *testing.T) {
	cl := startCluster(t)
	op := cl.client(t, "alice", ca.RoleOperator)
	ctx, cancel := context.WithTimeout(context.Background(), 40*time.Second)
	defer cancel()
	v := func(tag string) []byte { return []byte(strings.Replace(shop, "TAG", tag, 1)) }
	wait := func(r *sdk.Result, err error) {
		t.Helper()
		if err != nil {
			t.Fatal(err)
		}
		if done, err := op.WaitOperation(ctx, r.OperationID, sdk.WaitOptions{PollInterval: 20 * time.Millisecond}); err != nil || done.Phase != sdk.PhaseSucceeded {
			t.Fatalf("wait: %+v %v", done, err)
		}
	}
	preview := func(manifest []byte, want sdk.ApplyPreview) {
		t.Helper()
		if want.Changes == nil {
			want.Changes = []sdk.RevisionChange{}
		}
		if p, err := op.PreviewApply(ctx, manifest); err != nil || !reflect.DeepEqual(*p, want) {
			t.Errorf("preview: %+v %v, want %+v", p, err, want)
		}
	}
	stale := func(r *sdk.Result, err error) {
		t.Helper()
		if !errors.Is(err, sdk.ErrPrecondition) {
			t.Errorf("a stale apply: %+v %v", r, err)
		}
	}

	added := []sdk.RevisionChange{{Kind: "Workload", Name: "web", Change: sdk.ChangeAdded}}
	preview(v("1"), sdk.ApplyPreview{Box: "shop", Changed: true, Changes: added})
	if _, err := op.GetBox(ctx, "shop"); !errors.Is(err, sdk.ErrNotFound) {
		t.Errorf("the preview made the Box: %v", err)
	}
	stale(op.Apply(ctx, v("1"), sdk.ApplyOptions{IfRevision: 1})) // there is none
	wait(op.Apply(ctx, v("1"), sdk.ApplyOptions{IfNew: true, IdempotencyKey: "one"}))
	stale(op.Apply(ctx, v("2"), sdk.ApplyOptions{IfNew: true}))
	if again, err := op.Apply(ctx, v("1"), sdk.ApplyOptions{IfNew: true, IdempotencyKey: "one"}); err != nil || again.Revision != 1 {
		t.Errorf("a retry: %+v %v", again, err)
	}

	preview(v("1"), sdk.ApplyPreview{Box: "shop", Revision: 1})
	env := strings.Replace(string(v("2")), "replicas: 2", "replicas: 3\n  env: [{name: PASSWORD, value: dummy-Passw0rd}]", 1)
	preview([]byte(env), sdk.ApplyPreview{Box: "shop", Revision: 1, Changed: true, Changes: []sdk.RevisionChange{{Kind: "Workload", Name: "web", Change: sdk.ChangeChanged,
		Fields: []sdk.FieldChange{{Name: "env"}, {Name: "image", From: "registry.lab.example/web:1", To: "registry.lab.example/web:2"}, {Name: "replicas", From: "2", To: "3"}}}}})
	wait(op.Apply(ctx, []byte(env), sdk.ApplyOptions{IfRevision: 1}))
	if r, err := op.GetRevision(ctx, "shop", 2); err != nil || len(r.Changes) != 1 || len(r.Changes[0].Fields) != 3 {
		t.Errorf("the revision has other changes than the preview: %+v %v", r, err)
	}
	stale(op.Apply(ctx, v("3"), sdk.ApplyOptions{IfRevision: 1}))

	// A restart is kept, as Apply does.
	wait(op.RestartWorkload(ctx, "shop", "web", sdk.ActionOptions{}))
	preview([]byte(env), sdk.ApplyPreview{Box: "shop", Revision: 3})

	// Of several at once, for the same revision, one is made.
	var wg sync.WaitGroup
	made := make(chan *sdk.Result, 6)
	for i := range 6 {
		wg.Go(func() {
			r, err := op.Apply(ctx, v("1"+string(rune('0'+i))), sdk.ApplyOptions{IfRevision: 3})
			if err == nil {
				made <- r
			} else if !errors.Is(err, sdk.ErrConflict) {
				t.Errorf("at once: %v", err)
			}
		})
	}
	wg.Wait()
	if len(made) != 1 {
		t.Fatalf("%d applies were made", len(made))
	}
	wait(<-made, nil)

	if _, err := op.PreviewApply(ctx, []byte(strings.Replace(shop, "replicas: 2", "replicas: -1", 1))); !errors.Is(err, sdk.ErrInvalid) {
		t.Errorf("invalid: %v", err)
	}
	missing := append(v("1"), "  configs: [{ref: nope, mountPath: /x}]\n"...)
	if _, err := op.PreviewApply(ctx, missing); !errors.Is(err, sdk.ErrInvalid) || !strings.Contains(err.Error(), "does not exist") {
		t.Errorf("a missing Config: %v", err)
	}
	if _, err := op.Apply(ctx, missing, sdk.ApplyOptions{DryRun: true}); err != nil {
		t.Errorf("a dry run is as before: %v", err)
	}
	if _, err := cl.scoped(t, "billing").PreviewApply(ctx, v("1")); !errors.Is(err, sdk.ErrForbidden) {
		t.Errorf("another Box's deployer: %v", err)
	}
	for _, o := range []sdk.ApplyOptions{{IfRevision: -1}, {IfRevision: 1, IfNew: true}} {
		if _, err := op.Apply(ctx, v("1"), o); !errors.Is(err, sdk.ErrInvalid) {
			t.Errorf("%+v: %v", o, err)
		}
	}
}

// A master that knows no preview would also ignore the condition.
func TestConditionalApplyOldMaster(t *testing.T) {
	srv := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Query().Get("dryRun") != "true" {
			t.Error("the manifest was applied")
		}
		io.WriteString(w, `{"box":"shop","members":[],"valid":true}`)
	}))
	defer srv.Close()
	c, err := sdk.New(sdk.Config{Server: srv.URL, TLSConfig: srv.Client().Transport.(*http.Transport).TLSClientConfig})
	if err != nil {
		t.Fatal(err)
	}
	for _, o := range []sdk.ApplyOptions{{IfRevision: 3}, {IfNew: true}} {
		if _, err := c.Apply(context.Background(), []byte(shop), o); !errors.Is(err, sdk.ErrIncompatible) {
			t.Errorf("%+v: %v", o, err)
		}
	}
}
