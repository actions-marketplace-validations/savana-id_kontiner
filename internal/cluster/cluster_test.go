package cluster

import "testing"

func TestAvailable(t *testing.T) {
	n := Node{
		Allocatable: Resources{CPUMillis: 2000, MemBytes: 4 << 30},
		Allocated:   Resources{CPUMillis: 500, MemBytes: 1 << 30},
	}
	a := n.Available()
	if a.CPUMillis != 1500 || a.MemBytes != 3<<30 {
		t.Errorf("Available = %+v", a)
	}
}

func TestHasVolume(t *testing.T) {
	n := Node{Volumes: []string{"notes-data", "cache"}}
	if !n.HasVolume("notes-data") {
		t.Error("should have notes-data")
	}
	if n.HasVolume("missing") {
		t.Error("should not have missing")
	}
}

func TestAcceptStatus(t *testing.T) {
	if !AcceptStatus(3, 3) {
		t.Error("same generation should be accepted")
	}
	if AcceptStatus(3, 4) {
		t.Error("future generation should be rejected")
	}
	if AcceptStatus(3, 2) {
		t.Error("older generation should be ignored")
	}
}
