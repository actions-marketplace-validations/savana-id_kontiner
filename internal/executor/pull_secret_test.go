package executor

import (
	"context"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/image"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/master"
)

type fakePullMaterial struct {
	calls   atomic.Int32
	replies []map[string]map[string][]byte
}

func (f *fakePullMaterial) InstanceMaterial(_ context.Context, id string, gen uint64, csr string) (api.InstanceMaterial, error) {
	n := int(f.calls.Add(1)) - 1
	if n >= len(f.replies) {
		n = len(f.replies) - 1
	}
	return api.InstanceMaterial{Secrets: f.replies[n]}, nil
}

func TestPullContextWaitsForSecretsAndOrdersThem(t *testing.T) {
	src := &fakePullMaterial{replies: []map[string]map[string][]byte{
		{"ghcr": {"registry": []byte("ghcr.io"), "username": []byte("bot"), "password": []byte("first")}},
		{
			"ghcr": {"registry": []byte("ghcr.io"), "username": []byte("bot"), "password": []byte("first")},
			"hub":  {"config.json": []byte(`{"auths": {"ghcr.io": {"password": "second"}, "docker.io": {"username": "me", "password": "hub"}}}`)},
		},
	}}
	e := New(Config{Dir: t.TempDir(), Material: src})
	in := &inst{a: assignment("web-1", func(a *master.Assignment) {
		a.Spec.ImagePullSecrets = []manifest.ImagePullSecret{{Ref: "ghcr"}, {Ref: "hub"}}
	})}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	pullCtx, err := e.pullContext(ctx, in)
	if err != nil {
		t.Fatal(err)
	}
	if src.calls.Load() != 2 {
		t.Errorf("material fetched %d times, want 2 (wait for the missing Secret)", src.calls.Load())
	}
	kc := image.CredentialsFrom(pullCtx)
	if kc["ghcr.io"].Password != "first" || kc["index.docker.io"].Password != "hub" {
		t.Errorf("credentials = %+v (the first Secret wins for a host)", kc)
	}
}

func TestPullContextRejectsUnusableSecret(t *testing.T) {
	src := &fakePullMaterial{replies: []map[string]map[string][]byte{{"bad": {"token": []byte("x")}}}}
	e := New(Config{Dir: t.TempDir(), Material: src})
	in := &inst{a: assignment("web-1", func(a *master.Assignment) {
		a.Spec.ImagePullSecrets = []manifest.ImagePullSecret{{Ref: "bad"}}
	})}
	if _, err := e.pullContext(context.Background(), in); err == nil || !strings.Contains(err.Error(), "imagePullSecrets bad") {
		t.Errorf("err = %v", err)
	}
	// No pull Secrets: the context is returned as is.
	plain := &inst{a: assignment("web-2", nil)}
	ctx := context.Background()
	if got, err := e.pullContext(ctx, plain); err != nil || got != ctx {
		t.Errorf("no pull Secrets: %v %v", got, err)
	}
}
