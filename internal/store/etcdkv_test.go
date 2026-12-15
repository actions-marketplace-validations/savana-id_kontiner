package store

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestEtcdKVPersistsAndLocks(t *testing.T) {
	dir := t.TempDir()
	kv, err := OpenEtcd(EtcdOptions{Dir: filepath.Join(dir, "etcd")})
	if err != nil {
		t.Fatal(err)
	}
	if empty, _ := kv.Empty(); !empty {
		t.Error("new store not empty")
	}
	rev, _ := kv.Put("node/a", []byte("1"), 0)
	if _, err := OpenEtcd(EtcdOptions{Dir: filepath.Join(dir, "etcd")}); !errors.Is(err, ErrLocked) {
		t.Errorf("second process on the same store: %v, want ErrLocked", err)
	}
	kv.Close()

	kv = openTestEtcd(t, dir) // restart
	it, err := kv.Get("node/a")
	if err != nil || string(it.Value) != "1" || it.Revision != rev {
		t.Errorf("after restart: %+v %v (rev %d)", it, err, rev)
	}
	if empty, _ := kv.Empty(); empty {
		t.Error("store with data reported empty")
	}
}

func TestEtcdKVBackupImportEpoch(t *testing.T) {
	src := openTestEtcd(t, t.TempDir())
	src.Put("node/a", []byte("1"), -1)
	src.Put("assign/x", []byte("2"), -1)
	var b bytes.Buffer
	if err := src.Backup(&b); err != nil {
		t.Fatal(err)
	}
	// The backup is the same format the file store reads.
	if err := NewMemKV().load(bytes.NewReader(b.Bytes()), 0); err != nil {
		t.Fatalf("backup not a valid snapshot: %v", err)
	}

	dst := openTestEtcd(t, t.TempDir())
	dst.Put("stale", []byte("x"), -1)
	// Moving a store keeps the epoch.
	if ep, err := dst.Import(bytes.NewReader(b.Bytes()), true); err != nil || ep != 0 {
		t.Fatalf("import keeping epoch: %d %v", ep, err)
	}
	all, _ := dst.List("")
	if len(all) != 2 || string(all["assign/x"].Value) != "2" {
		t.Errorf("imported: %v (stale keys must go, the epoch key must not be listed)", all)
	}
	// A restore moves the epoch forward, past the current one.
	if ep, err := dst.Import(bytes.NewReader(b.Bytes()), false); err != nil || ep != 1 || dst.Epoch() != 1 {
		t.Errorf("restore: epoch %d %v", ep, err)
	}
	if ep, _ := dst.Import(bytes.NewReader(b.Bytes()), false); ep != 2 {
		t.Errorf("second restore of the same backup: epoch %d, want 2", ep)
	}
	// Corrupt input changes nothing.
	bad := strings.Replace(b.String(), `"node/a"`, `"node/b"`, 1)
	if _, err := dst.Import(strings.NewReader(bad), false); !errors.Is(err, ErrSnapshotCorrupt) {
		t.Errorf("corrupt backup: %v", err)
	}
	if _, err := dst.Get("node/a"); err != nil {
		t.Errorf("a rejected import touched the store: %v", err)
	}
}

// Another process (kt master backup) reads a running store through its
// private socket.
func TestDialEmbedded(t *testing.T) {
	dir := t.TempDir()
	kv := openTestEtcd(t, dir)
	kv.Put("node/a", []byte("1"), -1)
	c, err := DialEmbedded(filepath.Join(dir, "etcd"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if it, err := c.Get("node/a"); err != nil || string(it.Value) != "1" {
		t.Errorf("client read: %+v %v", it, err)
	}
	ep, _ := os.ReadFile(filepath.Join(dir, "etcd.endpoint"))
	sock := strings.TrimPrefix(string(ep), "unix://")
	if fi, err := os.Stat(sock); err != nil || fi.Mode().Perm()&0o077 != 0 {
		t.Errorf("socket %s: %v %v (must be private)", sock, fi.Mode(), err)
	}
	if _, err := DialEmbedded(filepath.Join(t.TempDir(), "etcd"), ""); !errors.Is(err, ErrEtcdUnavailable) {
		t.Errorf("no running store: %v", err)
	}
}

// A data directory too deep for a Unix socket path gets a private
// temporary socket instead.
func TestEtcdLongPath(t *testing.T) {
	dir := filepath.Join(t.TempDir(), strings.Repeat("d", 90))
	kv := openTestEtcd(t, dir)
	ep, _ := os.ReadFile(filepath.Join(dir, "etcd.endpoint"))
	if !strings.HasPrefix(string(ep), "unix://"+os.TempDir()) {
		t.Errorf("endpoint %s", ep)
	}
	if _, err := kv.Put("a", []byte("1"), -1); err != nil {
		t.Fatal(err)
	}
	c, err := DialEmbedded(filepath.Join(dir, "etcd"), "")
	if err != nil {
		t.Fatal(err)
	}
	defer c.Close()
	if _, err := c.Get("a"); err != nil {
		t.Error(err)
	}
}

// External mode: clients of a shared etcd, each under its own prefix, see
// only their own keys and epoch.
func TestEtcdExternalPrefixes(t *testing.T) {
	dir := t.TempDir()
	openTestEtcd(t, dir) // the "cluster"
	ep, _ := os.ReadFile(filepath.Join(dir, "etcd.endpoint"))
	open := func(prefix string) *EtcdKV {
		kv, err := OpenEtcd(EtcdOptions{Endpoints: []string{string(ep)}, Prefix: prefix})
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { kv.Close() })
		return kv
	}
	a, b := open("/a/"), open("/b/")
	for name, f := range kvSuite {
		if name == "ListAll" || name == "ConcurrentCAS" {
			continue // run below on a fresh prefix
		}
		t.Run(name, func(t *testing.T) { f(t, open("/suite-"+strings.ToLower(name)+"/")) })
	}
	a.Put("k", []byte("from a"), -1)
	var buf bytes.Buffer
	a.Backup(&buf)
	if _, err := b.Import(&buf, false); err != nil {
		t.Fatal(err)
	}
	if it, _ := b.Get("k"); string(it.Value) != "from a" {
		t.Error("import into b")
	}
	if a.Epoch() != 0 || b.Epoch() != 1 {
		t.Errorf("epochs a=%d b=%d: each prefix has its own", a.Epoch(), b.Epoch())
	}
	b.Put("only-b", []byte("x"), -1)
	if all, _ := a.List(""); len(all) != 1 {
		t.Errorf("a sees %v", all)
	}
	testListAll(t, open("/listall/"))
	testConcurrentCAS(t, open("/cas/"))
}
