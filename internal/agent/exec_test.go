package agent

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/logrelay"
)

// fakeRunc writes a runc stand-in: it prints its arguments, then behaves
// as the command asks (exit N, big, sleep).
func fakeRunc(t *testing.T) (bin, root string) {
	t.Helper()
	dir := t.TempDir()
	bin = filepath.Join(dir, "runc")
	script := `#!/bin/sh
echo "args: $*"
for last; do :; done
case $last in
fail) echo oops >&2; exit 7 ;;
big) head -c 400000 /dev/zero | tr '\0' x ;;
sleep) exec sleep 30 ;;
esac
`
	if err := os.WriteFile(bin, []byte(script), 0o755); err != nil {
		t.Fatal(err)
	}
	root = filepath.Join(dir, "state")
	if err := os.MkdirAll(filepath.Join(root, "box-web-1"), 0o700); err != nil {
		t.Fatal(err)
	}
	os.WriteFile(filepath.Join(root, "box-web-1", "state.json"), []byte("{}"), 0o600)
	return bin, root
}

func TestRuncExec(t *testing.T) {
	bin, root := fakeRunc(t)
	e := RuncExec{Binary: bin, Roots: []string{filepath.Join(t.TempDir(), "none"), root}}
	ctx := context.Background()

	res := e.Exec(ctx, logrelay.ExecRequest{Instance: "box-web-1", Command: []string{"wget", "-qO-", "ok"}, TimeoutSeconds: 5})
	if res.Error != "" || res.ExitCode != 0 || string(res.Stdout) != "args: --root "+root+" exec box-web-1 wget -qO- ok\n" {
		t.Errorf("ok: %+v (%s)", res, res.Stdout)
	}
	res = e.Exec(ctx, logrelay.ExecRequest{Instance: "box-web-1", Command: []string{"fail"}, TimeoutSeconds: 5})
	if res.ExitCode != 7 || string(res.Stderr) != "oops\n" || res.TimedOut {
		t.Errorf("fail: %+v", res)
	}
	res = e.Exec(ctx, logrelay.ExecRequest{Instance: "box-web-1", Command: []string{"big"}, TimeoutSeconds: 5})
	if !res.Truncated || len(res.Stdout) != execOutputMax {
		t.Errorf("big: truncated=%v len=%d", res.Truncated, len(res.Stdout))
	}
	start := time.Now()
	res = e.Exec(ctx, logrelay.ExecRequest{Instance: "box-web-1", Command: []string{"sleep"}, TimeoutSeconds: 1})
	if !res.TimedOut || res.ExitCode != 143 || time.Since(start) > 4*time.Second {
		t.Errorf("sleep: %+v after %s", res, time.Since(start))
	}
	for _, id := range []string{"gone-1", "../etc", "Bad"} {
		res = e.Exec(ctx, logrelay.ExecRequest{Instance: id, Command: []string{"true"}, TimeoutSeconds: 5})
		if res.Error == "" || len(res.Stdout) != 0 {
			t.Errorf("%s: %+v", id, res)
		}
	}
	if res := e.Exec(ctx, logrelay.ExecRequest{Instance: "box-web-1", Command: []string{"true"}, TimeoutSeconds: 5}); !strings.HasPrefix(string(res.Stdout), "args:") {
		t.Errorf("true: %+v", res)
	}
}
