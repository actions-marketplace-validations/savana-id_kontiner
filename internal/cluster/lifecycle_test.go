package cluster

import (
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/store"
)

func TestCordonDrainUncordon(t *testing.T) {
	r := NewNodeRegistry(store.NewMemKV())
	if err := r.Register(Node{Name: "w1", Arch: "amd64"}); err != nil {
		t.Fatal(err)
	}

	n, err := r.Cordon("w1")
	if err != nil || !n.Cordoned || n.Schedulable() {
		t.Fatalf("after cordon: %+v err=%v", n, err)
	}
	n, _ = r.SetDrain("w1", true)
	if !n.Draining || n.Schedulable() {
		t.Errorf("after drain: %+v", n)
	}
	n, _ = r.SetDrain("w1", false)
	n, _ = r.Uncordon("w1")
	if !n.Schedulable() {
		t.Errorf("after uncordon+undrain node should be schedulable: %+v", n)
	}
}

func TestFenceBumpsEpochAndInvalidatesToken(t *testing.T) {
	r := NewNodeRegistry(store.NewMemKV())
	if err := r.Register(Node{Name: "w1"}); err != nil {
		t.Fatal(err)
	}
	// A fresh node at epoch 0 accepts epoch-0 tokens.
	n, _ := r.Get("w1")
	if !n.ValidToken(0) {
		t.Fatal("fresh node should accept epoch 0")
	}

	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	fenced, err := r.Fence("w1", []string{"inst-1"}, []string{"vol-a"}, now)
	if err != nil {
		t.Fatal(err)
	}
	if !fenced.Fenced || fenced.FenceEpoch != 1 || !fenced.Cordoned {
		t.Fatalf("after fence: %+v", fenced)
	}
	if fenced.FenceInfo == nil || len(fenced.FenceInfo.Instances) != 1 {
		t.Fatalf("fence info not recorded: %+v", fenced.FenceInfo)
	}
	if fenced.Schedulable() {
		t.Error("fenced node must not be schedulable")
	}
	if fenced.ValidToken(0) || fenced.ValidToken(1) {
		t.Error("fenced node must reject all tokens until unfenced")
	}

	// Fence is idempotent: epoch is not bumped again.
	again, _ := r.Fence("w1", nil, nil, now)
	if again.FenceEpoch != 1 {
		t.Errorf("re-fence bumped epoch to %d, want 1", again.FenceEpoch)
	}

	// Unfence without evidence is refused.
	if _, err := r.Unfence("w1", StopEvidence{}); err != ErrInsufficientEvidence {
		t.Errorf("unfence without evidence = %v, want ErrInsufficientEvidence", err)
	}
	// Evidence that does not cover the fenced instance is refused.
	if _, err := r.Unfence("w1", StopEvidence{Method: "stop", StoppedInstances: []string{"other"}, UnmountedVolumes: []string{"vol-a"}}); err != ErrInsufficientEvidence {
		t.Errorf("incomplete evidence = %v, want ErrInsufficientEvidence", err)
	}

	// Full evidence clears the fence but keeps the node cordoned and keeps the
	// bumped epoch (stale token still rejected).
	recovered, err := r.Unfence("w1", StopEvidence{Method: "stop", StoppedInstances: []string{"inst-1"}, UnmountedVolumes: []string{"vol-a"}})
	if err != nil {
		t.Fatal(err)
	}
	if recovered.Fenced || !recovered.Cordoned {
		t.Errorf("after unfence: want cleared+cordoned, got %+v", recovered)
	}
	if !recovered.ValidToken(1) || recovered.ValidToken(0) {
		t.Errorf("recovered node token handling wrong: %+v", recovered)
	}
}

func TestUnhealthyAndHeartbeat(t *testing.T) {
	r := NewNodeRegistry(store.NewMemKV())
	if err := r.Register(Node{Name: "w1"}); err != nil {
		t.Fatal(err)
	}
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)

	// Never-seen node is not flagged unhealthy here.
	n, _ := r.Get("w1")
	if n.Unhealthy(now, 30*time.Second) {
		t.Error("never-heartbeated node should not be unhealthy by this check")
	}

	n, _ = r.Heartbeat("w1", now)
	if n.Unhealthy(now.Add(10*time.Second), 30*time.Second) {
		t.Error("node within grace should be healthy")
	}
	if !n.Unhealthy(now.Add(31*time.Second), 30*time.Second) {
		t.Error("node past grace should be unhealthy")
	}
}
