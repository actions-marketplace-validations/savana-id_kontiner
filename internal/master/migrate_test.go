package master

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/savana-id/kontiner/internal/store"
)

// writeFileState writes master/state.json as a master before etcd left it:
// one node and control-plane epoch 3.
func writeFileState(t *testing.T, dataDir string) {
	t.Helper()
	m := store.NewMemKV()
	m.Put("node/w1", []byte(`{"name":"w1"}`), 0)
	// Each Restore advances the epoch by one: three gives epoch 3.
	for range 3 {
		var b bytes.Buffer
		if err := m.Snapshot(&b); err != nil {
			t.Fatal(err)
		}
		m = store.NewMemKV()
		if err := m.Restore(&b); err != nil {
			t.Fatal(err)
		}
	}
	var out bytes.Buffer
	if err := m.Snapshot(&out); err != nil {
		t.Fatal(err)
	}
	os.MkdirAll(filepath.Join(dataDir, "master"), 0o700)
	if err := os.WriteFile(statePath(dataDir), out.Bytes(), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestMigrateFileStateIntoEtcd(t *testing.T) {
	dir := t.TempDir()
	writeFileState(t, dir)
	m, err := Bootstrap(dir)
	t.Cleanup(func() { m.Close() })
	if err != nil {
		t.Fatal(err)
	}
	if it, err := m.KV.Get("node/w1"); err != nil || string(it.Value) != `{"name":"w1"}` {
		t.Errorf("node not moved: %+v %v", it, err)
	}
	if ep := m.KV.(interface{ Epoch() int64 }).Epoch(); ep != 3 {
		t.Errorf("epoch %d, want 3 (kept, so workers carry on)", ep)
	}
	m.Close()
	if _, err := os.Stat(statePath(dir)); !errors.Is(err, os.ErrNotExist) {
		t.Error("state.json still in place: it would be imported again")
	}
	if _, err := os.Stat(statePath(dir) + ".moved-to-etcd"); err != nil {
		t.Errorf("old state not kept aside: %v", err)
	}
	// Starting again does not touch etcd's state.
	m, err = Bootstrap(dir)
	t.Cleanup(func() { m.Close() })
	if err != nil {
		t.Fatal(err)
	}
	m.KV.Put("node/w2", []byte("{}"), 0)
	m.Close()

	// A state.json that reappears next to a populated etcd is refused.
	writeFileState(t, dir)
	if _, err := Bootstrap(dir); err == nil || !strings.Contains(err.Error(), "etcd already holds state") {
		t.Errorf("file beside a populated etcd: %v", err)
	}
}

// An import interrupted before the rename runs again, replacing what it
// left behind.
func TestMigrateResumesAfterCrash(t *testing.T) {
	dir := t.TempDir()
	kv, err := store.OpenEtcd(store.EtcdOptions{Dir: etcdDir(dir)})
	if err != nil {
		t.Fatal(err)
	}
	kv.Put("half/written", []byte("x"), -1) // what the crashed import left
	kv.Close()
	writeFileState(t, dir)
	os.WriteFile(statePath(dir)+".migrating", nil, 0o600)

	m, err := Bootstrap(dir)
	t.Cleanup(func() { m.Close() })
	if err != nil {
		t.Fatal(err)
	}
	defer m.Close()
	all, _ := m.KV.List("")
	if len(all) != 1 || all["node/w1"].Value == nil {
		t.Errorf("after resumed import: %v", all)
	}
	if _, err := os.Stat(statePath(dir) + ".migrating"); !errors.Is(err, os.ErrNotExist) {
		t.Error("marker left behind")
	}
}

// A master of the previous version still running on state.json blocks the
// move: it would keep writing to the file.
func TestMigrateRefusesWhileOldMasterRuns(t *testing.T) {
	dir := t.TempDir()
	writeFileState(t, dir)
	old, err := store.OpenFileKV(statePath(dir)) // holds state.json.lock
	if err != nil {
		t.Fatal(err)
	}
	defer old.Close()
	if _, err := Bootstrap(dir); !errors.Is(err, store.ErrLocked) {
		t.Errorf("migration while the old master runs: %v", err)
	}
}
