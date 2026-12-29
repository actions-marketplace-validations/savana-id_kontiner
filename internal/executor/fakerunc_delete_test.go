package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"sync"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/runtime"
)

// A container that was deleted stays deleted, as with the real runc: the
// foreground run --keep that ends with it does not bring its state back.
func TestFakeRuncDeleteWhileRunEnds(t *testing.T) {
	h := newHarness(t)
	var wg sync.WaitGroup
	for w := range 8 {
		wg.Go(func() {
			for i := range 15 {
				id := fmt.Sprintf("gone-%d-%d", w, i)
				if err := runAndDelete(h, id); err != nil {
					t.Errorf("%s: %v", id, err)
				}
			}
		})
	}
	wg.Wait()
}

func runAndDelete(h *harness, id string) error {
	ctx := context.Background()
	bundle := filepath.Join(h.dir, "bundles", id)
	if err := os.MkdirAll(bundle, 0o755); err != nil {
		return err
	}
	raw, err := json.Marshal(map[string]any{"process": map[string]any{"args": []string{"/bin/sleep", "60"}}, "root": map[string]any{"path": "/"}})
	if err != nil {
		return err
	}
	if err := os.WriteFile(filepath.Join(bundle, "config.json"), raw, 0o600); err != nil {
		return err
	}
	cmd := h.runc.RunCommand(id, bundle)
	if err := cmd.Start(); err != nil {
		return err
	}
	var st runtime.State
	for range 1000 {
		if st, err = h.runc.State(ctx, id); err == nil {
			break
		}
		time.Sleep(5 * time.Millisecond)
	}
	if err == nil {
		err = h.runc.Delete(ctx, id, true)
	}
	if err != nil {
		_ = cmd.Process.Kill()
		_ = cmd.Wait()
		return err
	}
	_, now := h.runc.State(ctx, id)
	_ = cmd.Wait()
	_, after := h.runc.State(ctx, id)
	if now == nil || after == nil {
		return fmt.Errorf("container still present after delete (pid %d)", st.Pid)
	}
	return nil
}
