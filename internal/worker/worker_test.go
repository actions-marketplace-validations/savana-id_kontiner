package worker

import (
	"bytes"
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/savana-id/kontiner/internal/preflight"
)

// okProber describes a compliant host. FSType is unknown so the btrfs check
// warns rather than fails, which does not block bootstrap.
type okProber struct{}

func (okProber) Exists(string) bool { return true }

func (okProber) ReadFile(path string) (string, error) {
	switch path {
	case "/sys/fs/cgroup/cgroup.controllers":
		return "cpu memory pids", nil
	case "/proc/sys/net/ipv4/ip_forward":
		return "1", nil
	}
	return "", errors.New("no such file")
}

func (okProber) LookPath(name string) (string, error) { return "/usr/bin/" + name, nil }

func (okProber) FSType(string) (int64, error) { return 0, errors.New("unknown") }

// noRuncProber is compliant except that runc is missing, so preflight fails.
type noRuncProber struct{ okProber }

func (noRuncProber) LookPath(name string) (string, error) {
	if name == "runc" {
		return "", errors.New("not found")
	}
	return "/usr/bin/" + name, nil
}

func TestBootstrapHealthy(t *testing.T) {
	dir := t.TempDir()
	agent, results, err := Bootstrap(okProber{}, Config{DataDir: dir, Standalone: true})
	if err != nil {
		t.Fatalf("Bootstrap: %v", err)
	}
	if preflight.HasFailures(results) {
		t.Fatalf("unexpected preflight failures: %+v", results)
	}
	if agent.State.NodeID == "" {
		t.Error("expected a non-empty node ID")
	}
	for _, d := range []string{"images", "volumes", "instances"} {
		if _, err := os.Stat(filepath.Join(dir, d)); err != nil {
			t.Errorf("expected %s to exist: %v", d, err)
		}
	}
	if _, err := os.Stat(filepath.Join(dir, "worker.json")); err != nil {
		t.Errorf("expected worker.json: %v", err)
	}
}

func TestBootstrapPreflightFailAborts(t *testing.T) {
	dir := t.TempDir()
	agent, results, err := Bootstrap(noRuncProber{}, Config{DataDir: dir})
	if err == nil {
		t.Fatal("expected bootstrap to fail when runc is missing")
	}
	if agent != nil {
		t.Error("expected nil agent on failure")
	}
	if !preflight.HasFailures(results) {
		t.Error("expected preflight results to report a failure")
	}
	// Data dir must not have been provisioned.
	if _, err := os.Stat(filepath.Join(dir, "images")); !errors.Is(err, os.ErrNotExist) {
		t.Error("data dir should not be provisioned when preflight fails")
	}
}

func TestLoadOrInitStateIsStable(t *testing.T) {
	dir := t.TempDir()
	first, err := LoadOrInitState(dir, "worker-a", true)
	if err != nil {
		t.Fatal(err)
	}
	second, err := LoadOrInitState(dir, "ignored", false)
	if err != nil {
		t.Fatal(err)
	}
	if first.NodeID != second.NodeID {
		t.Errorf("node ID changed across loads: %s != %s", first.NodeID, second.NodeID)
	}
	if second.NodeName != "worker-a" {
		t.Errorf("expected persisted name worker-a, got %q", second.NodeName)
	}
}

func TestAgentRunStopsOnContextCancel(t *testing.T) {
	agent := &Agent{Config: Config{DataDir: "/tmp/x", Standalone: true}, State: State{NodeID: "abc"}}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	var log bytes.Buffer
	if err := agent.Run(ctx, &log); err != nil {
		t.Fatalf("Run: %v", err)
	}
	if !strings.Contains(log.String(), "ready") || !strings.Contains(log.String(), "stopping") {
		t.Errorf("expected ready and stopping logs, got:\n%s", log.String())
	}
}

// ext4Prober is compliant except that the data dir is on ext4.
type ext4Prober struct{ okProber }

func (ext4Prober) FSType(string) (int64, error) { return 0xEF53, nil }

func TestAllowNonBtrfsOnlyDowngradesBtrfs(t *testing.T) {
	if _, _, err := Bootstrap(ext4Prober{}, Config{DataDir: t.TempDir()}); err == nil {
		t.Fatal("ext4 data dir accepted without AllowNonBtrfs")
	}
	_, results, err := Bootstrap(ext4Prober{}, Config{DataDir: t.TempDir(), AllowNonBtrfs: true})
	if err != nil {
		t.Fatalf("AllowNonBtrfs: %v", err)
	}
	for _, r := range results {
		if r.Name == "btrfs" && (r.Status != preflight.Warn || !strings.Contains(r.Detail, "allow-non-btrfs")) {
			t.Errorf("btrfs result = %+v", r)
		}
	}
	// Other failures still abort.
	if _, _, err := Bootstrap(noRuncProber{}, Config{DataDir: t.TempDir(), AllowNonBtrfs: true}); err == nil {
		t.Error("missing runc accepted with AllowNonBtrfs")
	}
}
