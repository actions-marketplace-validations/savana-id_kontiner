package cluster

import (
	"errors"
	"testing"

	"github.com/savana-id/kontiner/internal/store"
)

func TestNodeRegistry(t *testing.T) {
	r := NewNodeRegistry(store.NewMemKV())

	if err := r.Register(Node{Name: "worker-a", Arch: "amd64"}); err != nil {
		t.Fatal(err)
	}
	if err := r.Register(Node{Name: "worker-b", Arch: "arm64"}); err != nil {
		t.Fatal(err)
	}

	// Create-only: re-registering a name fails.
	if err := r.Register(Node{Name: "worker-a"}); err == nil {
		t.Error("re-registering an existing node should fail")
	}

	got, err := r.Get("worker-b")
	if err != nil {
		t.Fatal(err)
	}
	if got.Arch != "arm64" {
		t.Errorf("worker-b arch = %q, want arm64", got.Arch)
	}

	list, err := r.List()
	if err != nil {
		t.Fatal(err)
	}
	if len(list) != 2 || list[0].Name != "worker-a" || list[1].Name != "worker-b" {
		t.Errorf("List = %+v, want sorted [worker-a worker-b]", list)
	}

	if _, err := r.Get("missing"); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("Get missing = %v, want ErrNotFound", err)
	}

	if err := r.Register(Node{Name: ""}); err == nil {
		t.Error("empty node name should be rejected")
	}
}
