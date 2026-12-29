package cli

import (
	"errors"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

// ask runs node join on a terminal where typed is entered at the prompt, and
// returns what the terminal showed.
func ask(t *testing.T, typed string, act func(), args ...string) (code int, screen, stderr string) {
	t.Helper()
	ptm, pts, err := openTestPTY()
	if err != nil {
		t.Skip("no pseudo-terminals here:", err)
	}
	defer ptm.Close()
	before, _ := unix.IoctlGetTermios(int(pts.Fd()), unix.TCGETS)
	keep, err := os.OpenFile(pts.Name(), os.O_RDWR|unix.O_NOCTTY, 0) // the command closes its own
	if err != nil {
		t.Fatal(err)
	}
	defer keep.Close()
	old := openTTY
	openTTY = func() (*os.File, error) { return pts, nil }
	defer func() { openTTY = old }()
	seen := make(chan string, 1)
	go func() {
		var all []byte
		buf := make([]byte, 256)
		asked := false
		for {
			n, err := ptm.Read(buf)
			all = append(all, buf[:n]...)
			if !asked && strings.Contains(string(all), "token: ") {
				asked = true
				io.WriteString(ptm, typed)
				if act != nil {
					act()
				}
			}
			if err != nil || asked && strings.Contains(string(all), "\n") {
				seen <- string(all)
				return
			}
		}
	}()
	code, _, stderr = run(args...)
	select {
	case screen = <-seen:
	case <-time.After(5 * time.Second):
		t.Fatal("the terminal showed no end of the question")
	}
	after, _ := unix.IoctlGetTermios(int(keep.Fd()), unix.TCGETS)
	if after.Lflag != before.Lflag || after.Lflag&unix.ECHO == 0 {
		t.Errorf("terminal mode not restored: %#x -> %#x", before.Lflag, after.Lflag)
	}
	return code, screen, stderr
}

func TestNodeJoinAsksForToken(t *testing.T) {
	t.Setenv("KONTINER_JOIN_TOKEN", "")
	e := startAPI(t)
	token, err := e.m.IssueEnrollmentToken(time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	join := func(name string) []string {
		return []string{"node", "join", "--data-dir", t.TempDir(), "--server", e.url, "--ca-file", filepath.Join(e.creds, "ca.crt"), "--name", name}
	}
	code, screen, stderr := ask(t, token+"\n", nil, join("w1")...)
	if code != 0 || strings.Contains(screen, token) || strings.Contains(stderr, token) {
		t.Fatalf("join = %d, screen %q, %q", code, screen, stderr)
	}
	if _, err := e.m.Nodes.Get("w1"); err != nil {
		t.Error(err)
	}
	if code, _, stderr := ask(t, token+"\n", nil, join("w2")...); code != 1 || strings.Contains(stderr, token) {
		t.Errorf("used token = %d %q", code, stderr)
	}
	if code, _, stderr := ask(t, "\n", nil, join("w3")...); code != 1 || !strings.Contains(stderr, "nothing was entered") {
		t.Errorf("empty = %d %q", code, stderr)
	}
	interrupt := func() { _ = unix.Kill(os.Getpid(), unix.SIGINT) }
	if code, _, stderr := ask(t, "half", interrupt, join("w4")...); code != 1 || !strings.Contains(stderr, "interrupted") {
		t.Errorf("interrupted = %d %q", code, stderr)
	}
	defer func(old func() (*os.File, error)) { openTTY = old }(openTTY)
	openTTY = func() (*os.File, error) { return nil, errors.New("no terminal") }
	if code, _, stderr := run(join("w5")...); code != 2 || !strings.Contains(stderr, "KONTINER_JOIN_TOKEN") {
		t.Errorf("no terminal = %d %q", code, stderr)
	}
}
