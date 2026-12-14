package image

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"sync"
	"testing"
)

// stepFetcher writes its file, then waits for the test to let it finish
// (or fail), so two pulls of one digest can overlap at will.
type stepFetcher struct {
	content string
	wrote   chan struct{}
	finish  chan error
}

func (f *stepFetcher) Fetch(_ context.Context, _ Reference, _ Digest, _ Platform, rootfs string) (Config, error) {
	if err := os.MkdirAll(filepath.Join(rootfs, "bin"), 0o755); err != nil {
		return Config{}, err
	}
	if err := os.WriteFile(filepath.Join(rootfs, "bin", "app"), []byte(f.content), 0o755); err != nil {
		return Config{}, err
	}
	close(f.wrote)
	if err := <-f.finish; err != nil {
		return Config{}, err
	}
	return Config{Cmd: []string{f.content}}, nil
}

func newStep(content string) *stepFetcher {
	return &stepFetcher{content: content, wrote: make(chan struct{}), finish: make(chan error, 1)}
}

func ensureAsync(p Puller, dig Digest) <-chan error {
	ch := make(chan error, 1)
	go func() {
		ref := Reference{Domain: "registry.lab.example", Repository: "web", Digest: dig}
		_, err := p.Ensure(context.Background(), ref, CurrentPlatform())
		ch <- err
	}()
	return ch
}

// Two pulls of one digest overlap; the one that fails must not remove or
// corrupt what the other one committed, and neither sees the other's
// half-written files.
func TestConcurrentPullFailureKeepsOtherPull(t *testing.T) {
	for _, order := range []string{"good commits first", "bad fails first"} {
		t.Run(order, func(t *testing.T) {
			dig := testDigest(t, 'd')
			cache := NewCache(t.TempDir())
			good, bad := newStep("good"), newStep("partial")
			okErr := ensureAsync(Puller{Fetcher: good, Cache: cache}, dig)
			badErr := ensureAsync(Puller{Fetcher: bad, Cache: cache}, dig)
			<-good.wrote
			<-bad.wrote
			if order == "good commits first" {
				good.finish <- nil
				if err := <-okErr; err != nil {
					t.Fatal(err)
				}
				bad.finish <- errors.New("layer digest mismatch")
				<-badErr
			} else {
				bad.finish <- errors.New("layer digest mismatch")
				if err := <-badErr; err == nil {
					t.Fatal("failed pull reported success")
				}
				good.finish <- nil
				if err := <-okErr; err != nil {
					t.Fatal(err)
				}
			}
			if !cache.Has(dig) {
				t.Fatal("the successful pull's image is gone")
			}
			if b, err := os.ReadFile(filepath.Join(cache.RootfsDir(dig), "bin", "app")); err != nil || string(b) != "good" {
				t.Errorf("cached bin/app = %q, %v", b, err)
			}
			if cfg, err := cache.Config(dig); err != nil || len(cfg.Cmd) != 1 || cfg.Cmd[0] != "good" {
				t.Errorf("config = %+v, %v", cfg, err)
			}
			if ds, _ := cache.List(); len(ds) != 1 || ds[0] != dig {
				t.Errorf("List = %v", ds)
			}
		})
	}
}

// Many concurrent pulls of one digest all succeed with one complete entry.
func TestConcurrentPullsAllSucceed(t *testing.T) {
	dig := testDigest(t, 'e')
	cache := NewCache(t.TempDir())
	var wg sync.WaitGroup
	errs := make(chan error, 8)
	for i := 0; i < 8; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			f := newStep("same")
			f.finish <- nil
			errs <- <-ensureAsync(Puller{Fetcher: f, Cache: cache}, dig)
		}()
	}
	wg.Wait()
	close(errs)
	for err := range errs {
		if err != nil {
			t.Error(err)
		}
	}
	if b, _ := os.ReadFile(filepath.Join(cache.RootfsDir(dig), "bin", "app")); string(b) != "same" {
		t.Errorf("bin/app = %q", b)
	}
}
