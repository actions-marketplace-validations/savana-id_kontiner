package executor

import (
	"os"
	"path/filepath"
	"testing"
)

// CPUCores reads CgroupRoot/CgroupParent/<id>/cpu.stat; the first read has
// no rate yet.
func TestCPUCoresReadsInstanceCgroup(t *testing.T) {
	root := t.TempDir()
	e := New(Config{Dir: t.TempDir(), CgroupRoot: root})
	id := "shop-web-0123abcd"
	dir := filepath.Join(root, "kontiner", id)
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	write := func(usec string) {
		if err := os.WriteFile(filepath.Join(dir, "cpu.stat"), []byte("usage_usec "+usec+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	write("1000")
	if _, ok := e.CPUCores(id); ok {
		t.Fatal("rate on the first sample")
	}
	write("2000000")
	if c, ok := e.CPUCores(id); !ok || c <= 0 {
		t.Fatalf("second sample: %v %v", c, ok)
	}
	if _, ok := e.CPUCores("../escape"); ok {
		t.Error("read outside the cgroup parent")
	}
	if _, ok := e.CPUCores("shop-web-ffffffff"); ok {
		t.Error("rate for a missing cgroup")
	}
}
