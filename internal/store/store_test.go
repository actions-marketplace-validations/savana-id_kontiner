package store

import (
	"errors"
	"fmt"
	"path/filepath"
	"sync"
	"testing"
)

// kvSuite is what every KV must do the same way; it runs against each
// implementation.
var kvSuite = map[string]func(*testing.T, KV){
	"CreateOnly":             testCreateOnly,
	"CASUpdate":              testCASUpdate,
	"GetMissingAndDelete":    testGetMissingAndDelete,
	"ListPrefixAndValueCopy": testListPrefixAndValueCopy,
	"ConcurrentCAS":          testConcurrentCAS,
	"DeleteSemantics":        testDeleteSemantics,
	"ListAll":                testListAll,
}

func TestMemKV(t *testing.T) {
	for name, f := range kvSuite {
		t.Run(name, func(t *testing.T) { f(t, NewMemKV()) })
	}
}

func TestFileKV(t *testing.T) {
	for name, f := range kvSuite {
		t.Run(name, func(t *testing.T) {
			kv, err := OpenFileKV(filepath.Join(t.TempDir(), "state.json"))
			if err != nil {
				t.Fatal(err)
			}
			defer kv.Close()
			f(t, kv)
		})
	}
}

func TestEtcdKV(t *testing.T) {
	for name, f := range kvSuite {
		t.Run(name, func(t *testing.T) { f(t, openTestEtcd(t, t.TempDir())) })
	}
}

// openTestEtcd starts an embedded etcd in dir, closed when the test ends.
func openTestEtcd(t *testing.T, dir string) *EtcdKV {
	t.Helper()
	kv, err := OpenEtcd(EtcdOptions{Dir: filepath.Join(dir, "etcd")})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { kv.Close() })
	return kv
}

// testDeleteSemantics pins Delete's contract: no check deletes or reports
// ErrNotFound; a revision check on an absent key is a conflict.
func testDeleteSemantics(t *testing.T, kv KV) {
	if err := kv.Delete("gone", 0); !errors.Is(err, ErrNotFound) {
		t.Errorf("delete absent, no check = %v, want ErrNotFound", err)
	}
	if err := kv.Delete("gone", 7); !errors.Is(err, ErrConflict) {
		t.Errorf("delete absent, rev 7 = %v, want ErrConflict", err)
	}
	kv.Put("k", []byte("v"), -1)
	if err := kv.Delete("k", -1); err != nil {
		t.Errorf("delete, no check: %v", err)
	}
	// Put with a revision on an absent key conflicts too.
	if _, err := kv.Put("k", []byte("v"), 3); !errors.Is(err, ErrConflict) {
		t.Errorf("CAS on absent key = %v, want ErrConflict", err)
	}
}

// testListAll lists every key with the empty prefix.
func testListAll(t *testing.T, kv KV) {
	for _, k := range []string{"a", "b/c", "zz"} {
		kv.Put(k, []byte(k), -1)
	}
	all, err := kv.List("")
	if err != nil || len(all) != 3 || string(all["b/c"].Value) != "b/c" {
		t.Errorf("List(\"\") = %v, %v", all, err)
	}
}

func testCreateOnly(t *testing.T, kv KV) {
	rev, err := kv.Put("a", []byte("1"), 0)
	if err != nil {
		t.Fatal(err)
	}
	if rev <= 0 {
		t.Errorf("first rev = %d, want > 0", rev)
	}
	// Create-only again must conflict.
	if _, err := kv.Put("a", []byte("2"), 0); !errors.Is(err, ErrConflict) {
		t.Errorf("create-only over existing = %v, want ErrConflict", err)
	}
}

func testCASUpdate(t *testing.T, kv KV) {
	rev, _ := kv.Put("a", []byte("1"), 0)

	// Correct revision succeeds and bumps the revision.
	rev2, err := kv.Put("a", []byte("2"), rev)
	if err != nil {
		t.Fatal(err)
	}
	if rev2 <= rev {
		t.Errorf("revision did not advance: %d -> %d", rev, rev2)
	}
	// Stale revision conflicts.
	if _, err := kv.Put("a", []byte("3"), rev); !errors.Is(err, ErrConflict) {
		t.Errorf("stale CAS = %v, want ErrConflict", err)
	}
	// Upsert ignores the check.
	if _, err := kv.Put("a", []byte("4"), -1); err != nil {
		t.Errorf("upsert: %v", err)
	}
	it, _ := kv.Get("a")
	if string(it.Value) != "4" {
		t.Errorf("value = %q, want 4", it.Value)
	}
}

func testGetMissingAndDelete(t *testing.T, kv KV) {
	if _, err := kv.Get("x"); !errors.Is(err, ErrNotFound) {
		t.Errorf("Get missing = %v, want ErrNotFound", err)
	}
	rev, _ := kv.Put("x", []byte("1"), 0)
	if err := kv.Delete("x", rev+1); !errors.Is(err, ErrConflict) {
		t.Errorf("delete wrong rev = %v, want ErrConflict", err)
	}
	if err := kv.Delete("x", rev); err != nil {
		t.Errorf("delete correct rev: %v", err)
	}
	if _, err := kv.Get("x"); !errors.Is(err, ErrNotFound) {
		t.Error("key should be gone after delete")
	}
}

func testListPrefixAndValueCopy(t *testing.T, kv KV) {
	kv.Put("node/a", []byte("1"), 0)
	kv.Put("node/b", []byte("2"), 0)
	kv.Put("wl/c", []byte("3"), 0)

	nodes, err := kv.List("node/")
	if err != nil {
		t.Fatal(err)
	}
	if len(nodes) != 2 {
		t.Errorf("List(node/) = %d items, want 2", len(nodes))
	}
	// Mutating the returned value must not affect the store.
	nodes["node/a"].Value[0] = 'Z'
	it, _ := kv.Get("node/a")
	if string(it.Value) != "1" {
		t.Error("stored value should be isolated from returned copy")
	}
}

// testConcurrentCAS has many goroutines increment a counter via CAS with
// retry; the final value must equal the number of successful writers.
func testConcurrentCAS(t *testing.T, kv KV) {
	kv.Put("counter", []byte("0"), 0)

	const n = 50
	var wg sync.WaitGroup
	wg.Add(n)
	for i := 0; i < n; i++ {
		go func() {
			defer wg.Done()
			for {
				it, _ := kv.Get("counter")
				var v int
				fmt.Sscanf(string(it.Value), "%d", &v)
				_, err := kv.Put("counter", []byte(fmt.Sprintf("%d", v+1)), it.Revision)
				if err == nil {
					return
				}
				if !errors.Is(err, ErrConflict) {
					t.Errorf("unexpected error: %v", err)
					return
				}
			}
		}()
	}
	wg.Wait()

	it, _ := kv.Get("counter")
	if string(it.Value) != fmt.Sprintf("%d", n) {
		t.Errorf("counter = %q, want %d", it.Value, n)
	}
}
