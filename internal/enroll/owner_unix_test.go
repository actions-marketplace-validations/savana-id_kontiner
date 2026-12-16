//go:build unix

package enroll

import (
	"os"
	"path/filepath"
	"syscall"
	"testing"
	"time"
)

type chownCall struct {
	path     string
	uid, gid int
}

// fakeRoot makes the store believe it runs as root (euid 0) and records
// chown calls instead of making them.
func fakeRoot(t *testing.T, euid int) *[]chownCall {
	t.Helper()
	var calls []chownCall
	oldEuid, oldChown := geteuid, chown
	geteuid = func() int { return euid }
	chown = func(path string, uid, gid int) error {
		calls = append(calls, chownCall{path, uid, gid})
		return nil
	}
	t.Cleanup(func() { geteuid, chown = oldEuid, oldChown })
	return &calls
}

func dirOwner(t *testing.T, dir string) (int, int) {
	t.Helper()
	fi, err := os.Stat(dir)
	if err != nil {
		t.Fatal(err)
	}
	st := fi.Sys().(*syscall.Stat_t)
	return int(st.Uid), int(st.Gid)
}

// Issuing a token as root (sudo kt node token create --data-dir ...) must
// leave the store and its lock owned by the master's user, who owns the
// directory, so the running master can still read them.
func TestIssueAsRootKeepsDirectoryOwner(t *testing.T) {
	dir := t.TempDir()
	uid, gid := dirOwner(t, dir)
	if uid == 0 {
		t.Skip("the test directory is owned by root; the fix applies to other owners")
	}
	calls := fakeRoot(t, 0)
	path := filepath.Join(dir, "tokens.json")
	if _, _, err := NewStore(path).Issue(time.Hour); err != nil {
		t.Fatal(err)
	}
	var lock, store bool
	for _, c := range *calls {
		if c.uid != uid || c.gid != gid {
			t.Errorf("chown %s to %d:%d, want the directory owner %d:%d", c.path, c.uid, c.gid, uid, gid)
		}
		switch {
		case c.path == path+".lock":
			lock = true
		case filepath.Dir(c.path) == dir && filepath.Base(c.path) != "tokens.json.lock":
			store = true // the temp file, renamed over tokens.json afterwards
		}
	}
	if !lock || !store {
		t.Fatalf("chown calls %+v: want the lock file and the new store file", *calls)
	}
}

func TestIssueAsUserLeavesOwnership(t *testing.T) {
	calls := fakeRoot(t, 1000)
	if _, _, err := NewStore(filepath.Join(t.TempDir(), "tokens.json")).Issue(time.Hour); err != nil {
		t.Fatal(err)
	}
	if len(*calls) != 0 {
		t.Fatalf("a non-root writer changed ownership: %+v", *calls)
	}
}
