package image

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"
)

type fakeResolver struct {
	dig   Digest
	calls int
	fail  bool
}

func (r *fakeResolver) Resolve(context.Context, Reference, Platform) (Digest, error) {
	r.calls++
	if r.fail {
		return Digest{}, errors.New("resolve failed")
	}
	return r.dig, nil
}

type fakeFetcher struct {
	calls int
	fail  bool
	files map[string]string // rootfs-relative path -> content
}

func (f *fakeFetcher) Fetch(_ context.Context, _ Reference, _ Digest, _ Platform, rootfsDir string) (Config, error) {
	f.calls++
	if f.fail {
		return Config{}, errors.New("fetch failed")
	}
	for name, content := range f.files {
		p := filepath.Join(rootfsDir, name)
		if err := os.MkdirAll(filepath.Dir(p), 0o700); err != nil {
			return Config{}, err
		}
		if err := os.WriteFile(p, []byte(content), 0o644); err != nil {
			return Config{}, err
		}
	}
	return Config{Cmd: []string{"/bin/sh"}}, nil
}

func testDigest(t *testing.T, c byte) Digest {
	t.Helper()
	d, err := ParseDigest("sha256:" + repeat(string(c), 64))
	if err != nil {
		t.Fatal(err)
	}
	return d
}

func TestPullerEnsureResolvesTagAndCaches(t *testing.T) {
	dig := testDigest(t, 'a')
	cache := NewCache(t.TempDir())
	res := &fakeResolver{dig: dig}
	fetch := &fakeFetcher{files: map[string]string{"bin/sh": "x"}}
	p := Puller{Resolver: res, Fetcher: fetch, Cache: cache}

	ref, err := ParseReference("registry.lab.example/notes:1.0")
	if err != nil {
		t.Fatal(err)
	}
	got, err := p.Ensure(context.Background(), ref, CurrentPlatform())
	if err != nil {
		t.Fatalf("Ensure: %v", err)
	}
	if got.String() != dig.String() {
		t.Errorf("digest = %s, want %s", got, dig)
	}
	if !cache.Has(dig) {
		t.Error("image should be cached after Ensure")
	}

	// Second call: the tag is resolved again (to learn its digest), but the
	// cached rootfs means no re-fetch.
	if _, err := p.Ensure(context.Background(), ref, CurrentPlatform()); err != nil {
		t.Fatal(err)
	}
	if res.calls != 2 {
		t.Errorf("resolver called %d times, want 2 (once per Ensure for a tag)", res.calls)
	}
	if fetch.calls != 1 {
		t.Errorf("fetcher called %d times, want 1 (cache hit avoids re-fetch)", fetch.calls)
	}
}

func TestPullerEnsurePinnedDigestSkipsResolve(t *testing.T) {
	dig := testDigest(t, 'b')
	cache := NewCache(t.TempDir())
	res := &fakeResolver{fail: true} // would error if called
	fetch := &fakeFetcher{}
	p := Puller{Resolver: res, Fetcher: fetch, Cache: cache}

	ref, err := ParseReference("notes@" + dig.String())
	if err != nil {
		t.Fatal(err)
	}
	got, err := p.Ensure(context.Background(), ref, CurrentPlatform())
	if err != nil {
		t.Fatalf("Ensure with pinned digest: %v", err)
	}
	if got.String() != dig.String() {
		t.Errorf("digest = %s, want %s", got, dig)
	}
	if res.calls != 0 {
		t.Errorf("resolver should not be called for a pinned digest, got %d", res.calls)
	}
}

func TestPullerEnsureFetchFailureCleansUp(t *testing.T) {
	dig := testDigest(t, 'c')
	cache := NewCache(t.TempDir())
	p := Puller{
		Resolver: &fakeResolver{dig: dig},
		Fetcher:  &fakeFetcher{fail: true},
		Cache:    cache,
	}
	ref, _ := ParseReference("notes:1.0")
	if _, err := p.Ensure(context.Background(), ref, CurrentPlatform()); err == nil {
		t.Fatal("expected an error when fetch fails")
	}
	if cache.Has(dig) {
		t.Error("failed fetch must not leave the image marked present")
	}
	if _, err := os.Stat(cache.Dir(dig)); !errors.Is(err, os.ErrNotExist) {
		t.Error("failed fetch should remove the partial cache directory")
	}
}

func TestRootFSPrepareAndDiscard(t *testing.T) {
	dig := testDigest(t, 'd')
	cache := NewCache(t.TempDir())
	p := Puller{
		Resolver: &fakeResolver{dig: dig},
		Fetcher:  &fakeFetcher{files: map[string]string{"etc/hostname": "notes", "bin/true": ""}},
		Cache:    cache,
	}
	ref, _ := ParseReference("notes:1.0")
	if _, err := p.Ensure(context.Background(), ref, CurrentPlatform()); err != nil {
		t.Fatal(err)
	}

	r := RootFS{Cache: cache, Snapshotter: CopySnapshotter{}}
	dest := filepath.Join(t.TempDir(), "inst-1", "rootfs")
	if err := r.Prepare(context.Background(), dig, dest); err != nil {
		t.Fatalf("Prepare: %v", err)
	}
	b, err := os.ReadFile(filepath.Join(dest, "etc/hostname"))
	if err != nil || string(b) != "notes" {
		t.Errorf("disposable rootfs missing content: %q, %v", b, err)
	}

	if err := r.Discard(context.Background(), dest); err != nil {
		t.Fatalf("Discard: %v", err)
	}
	if _, err := os.Stat(dest); !errors.Is(err, os.ErrNotExist) {
		t.Error("discarded rootfs should be gone")
	}
}

func TestRootFSPrepareUncachedFails(t *testing.T) {
	cache := NewCache(t.TempDir())
	r := RootFS{Cache: cache, Snapshotter: CopySnapshotter{}}
	if err := r.Prepare(context.Background(), testDigest(t, 'e'), filepath.Join(t.TempDir(), "rootfs")); err == nil {
		t.Fatal("expected error preparing an uncached image")
	}
}
