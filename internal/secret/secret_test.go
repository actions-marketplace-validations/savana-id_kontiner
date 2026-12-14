package secret

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

type mapFetcher struct {
	vals map[string][]byte
	err  error
}

func (f mapFetcher) Fetch(_ context.Context, path, key string) ([]byte, error) {
	if f.err != nil {
		return nil, f.err
	}
	v, ok := f.vals[path+"#"+key]
	if !ok {
		return nil, errors.New("not found")
	}
	return v, nil
}

func TestRenderFiles(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "secrets")
	f := mapFetcher{vals: map[string][]byte{
		"secret/app#token": []byte("s3cr3t"),
	}}
	r := Renderer{Fetcher: f}
	refs := []Ref{
		{Name: "token", Path: "secret/app", Key: "token", Mode: ModeFile, Target: "token"},
	}
	out, err := r.Render(context.Background(), dir, refs)
	if err != nil {
		t.Fatal(err)
	}

	b, err := os.ReadFile(filepath.Join(dir, "token"))
	if err != nil || string(b) != "s3cr3t" {
		t.Fatalf("token file = %q, %v", b, err)
	}
	fi, _ := os.Stat(filepath.Join(dir, "token"))
	if fi.Mode().Perm() != 0o400 {
		t.Errorf("token perms = %v, want 0400", fi.Mode().Perm())
	}
	di, _ := os.Stat(dir)
	if di.Mode().Perm() != 0o700 {
		t.Errorf("dir perms = %v, want 0700", di.Mode().Perm())
	}
	if len(out.Files) != 1 {
		t.Errorf("files = %v", out.Files)
	}
}

func TestRenderEnvModeDeferred(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "secrets")
	r := Renderer{Fetcher: mapFetcher{vals: map[string][]byte{"p#k": []byte("v")}}}
	refs := []Ref{{Name: "e", Path: "p", Key: "k", Mode: ModeEnv, Target: "E"}}
	if _, err := r.Render(context.Background(), dir, refs); !errors.Is(err, ErrEnvModeDeferred) {
		t.Errorf("err = %v, want ErrEnvModeDeferred", err)
	}
}

func TestRenderRejectsGroupOtherMode(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "secrets")
	r := Renderer{Fetcher: mapFetcher{vals: map[string][]byte{"p#k": []byte("v")}}}
	refs := []Ref{{Name: "x", Path: "p", Key: "k", Mode: ModeFile, Target: "x", FileMode: 0o444}}
	if _, err := r.Render(context.Background(), dir, refs); err == nil {
		t.Error("a mode granting group/other access should be rejected")
	}
}

func TestRenderChownToCaller(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "secrets")
	r := Renderer{
		Fetcher:  mapFetcher{vals: map[string][]byte{"p#k": []byte("v")}},
		Chown:    true,
		OwnerUID: os.Getuid(),
		OwnerGID: os.Getgid(),
	}
	refs := []Ref{{Name: "x", Path: "p", Key: "k", Mode: ModeFile, Target: "x"}}
	if _, err := r.Render(context.Background(), dir, refs); err != nil {
		t.Fatalf("chown to caller should succeed: %v", err)
	}
}

func TestRenderFetchErrorCleansUp(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "secrets")
	// First ref renders a file; second fails the fetch. The whole dir must be
	// cleaned so no partial secret remains.
	f := mapFetcher{vals: map[string][]byte{"ok#k": []byte("v")}}
	r := Renderer{Fetcher: f}
	refs := []Ref{
		{Name: "ok", Path: "ok", Key: "k", Mode: ModeFile, Target: "ok"},
		{Name: "bad", Path: "missing", Key: "k", Mode: ModeFile, Target: "bad"},
	}
	if _, err := r.Render(context.Background(), dir, refs); err == nil {
		t.Fatal("expected fetch error to propagate")
	}
	if _, err := os.Stat(dir); !os.IsNotExist(err) {
		t.Error("partial render must be cleaned up on failure")
	}
}

func TestRenderRejectsUnsafeTarget(t *testing.T) {
	dir := filepath.Join(t.TempDir(), "secrets")
	r := Renderer{Fetcher: mapFetcher{vals: map[string][]byte{"p#k": []byte("v")}}}
	for _, bad := range []string{"../escape", "/etc/passwd", "a/../../b"} {
		refs := []Ref{{Name: "x", Path: "p", Key: "k", Mode: ModeFile, Target: bad}}
		if _, err := r.Render(context.Background(), dir, refs); err == nil {
			t.Errorf("target %q should be rejected", bad)
		}
	}
}

func TestTmpfsMountOptions(t *testing.T) {
	m := TmpfsMount("/run/secrets", 1<<20)
	if m.Type != "tmpfs" {
		t.Errorf("type = %q", m.Type)
	}
	want := map[string]bool{"nosuid": true, "nodev": true, "noexec": true, "mode=0700": true, "size=1048576": true}
	for _, o := range m.Options {
		delete(want, o)
	}
	if len(want) != 0 {
		t.Errorf("missing tmpfs options: %v (got %v)", want, m.Options)
	}
}
