package runtime

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func baseOptions() Options {
	return Options{
		ID:         "inst-1",
		RootfsPath: "/var/lib/kontiner/instances/inst-1/rootfs",
		Args:       []string{"/app/notes"},
		UID:        1000,
		GID:        1000,
	}
}

func TestBuildSpecDefaults(t *testing.T) {
	spec, err := BuildSpec(baseOptions())
	if err != nil {
		t.Fatal(err)
	}
	if !spec.Process.NoNewPrivileges {
		t.Error("noNewPrivileges should default true")
	}
	if spec.Process.User.UID != 1000 || spec.Process.User.GID != 1000 {
		t.Errorf("unexpected user %+v", spec.Process.User)
	}
	if spec.Root.Readonly {
		t.Error("rootfs should default writable")
	}
	if spec.Process.Cwd != "/" {
		t.Errorf("cwd = %q, want /", spec.Process.Cwd)
	}
	// Minimal capabilities: dropped by default.
	if len(spec.Process.Capabilities.Bounding) != 0 {
		t.Errorf("capabilities should default empty, got %v", spec.Process.Capabilities.Bounding)
	}
	wantNS := map[string]bool{"pid": true, "ipc": true, "uts": true, "mount": true, "network": true}
	for _, ns := range spec.Linux.Namespaces {
		delete(wantNS, ns.Type)
	}
	if len(wantNS) != 0 {
		t.Errorf("missing namespaces: %v", wantNS)
	}
	if len(spec.Linux.MaskedPaths) == 0 || len(spec.Linux.ReadonlyPaths) == 0 {
		t.Error("expected masked and readonly paths")
	}
	if spec.Linux.Resources != nil {
		t.Error("resources should be nil when none are set")
	}
}

func TestBuildSpecResources(t *testing.T) {
	o := baseOptions()
	o.MilliCPU = 500
	o.MemoryBytes = 256 << 20
	o.PidsLimit = 128
	spec, err := BuildSpec(o)
	if err != nil {
		t.Fatal(err)
	}
	res := spec.Linux.Resources
	if res == nil || res.CPU == nil || res.Memory == nil || res.Pids == nil {
		t.Fatalf("missing resources: %+v", res)
	}
	if *res.CPU.Period != defaultCPUPeriod {
		t.Errorf("period = %d, want %d", *res.CPU.Period, defaultCPUPeriod)
	}
	if *res.CPU.Quota != 50000 { // 500m of a 100000us period
		t.Errorf("quota = %d, want 50000", *res.CPU.Quota)
	}
	if *res.Memory.Limit != 256<<20 {
		t.Errorf("memory = %d, want %d", *res.Memory.Limit, 256<<20)
	}
	if res.Pids.Limit != 128 {
		t.Errorf("pids = %d, want 128", res.Pids.Limit)
	}
}

func TestBuildSpecUserNamespace(t *testing.T) {
	o := baseOptions()
	o.UserNS = &IDMap{HostUID: 100000, HostGID: 100000, Size: 65536}
	spec, err := BuildSpec(o)
	if err != nil {
		t.Fatal(err)
	}
	hasUser := false
	for _, ns := range spec.Linux.Namespaces {
		if ns.Type == "user" {
			hasUser = true
		}
	}
	if !hasUser {
		t.Error("expected a user namespace")
	}
	if len(spec.Linux.UIDMappings) != 1 || spec.Linux.UIDMappings[0].HostID != 100000 {
		t.Errorf("unexpected uid mappings: %+v", spec.Linux.UIDMappings)
	}
}

func TestBuildSpecValidation(t *testing.T) {
	for name, mutate := range map[string]func(*Options){
		"empty id":     func(o *Options) { o.ID = "" },
		"empty rootfs": func(o *Options) { o.RootfsPath = "" },
		"empty args":   func(o *Options) { o.Args = nil },
	} {
		o := baseOptions()
		mutate(&o)
		if _, err := BuildSpec(o); err == nil {
			t.Errorf("%s: expected an error", name)
		}
	}
}

func TestWriteBundle(t *testing.T) {
	spec, err := BuildSpec(baseOptions())
	if err != nil {
		t.Fatal(err)
	}
	bundle := filepath.Join(t.TempDir(), "bundle")
	if err := WriteBundle(bundle, spec); err != nil {
		t.Fatal(err)
	}
	b, err := os.ReadFile(filepath.Join(bundle, "config.json"))
	if err != nil {
		t.Fatal(err)
	}
	var round Spec
	if err := json.Unmarshal(b, &round); err != nil {
		t.Fatalf("config.json not valid JSON: %v", err)
	}
	if round.Version != "1.0.2" || round.Root.Path != spec.Root.Path {
		t.Errorf("round trip mismatch: %+v", round)
	}
}

func TestRuncCommands(t *testing.T) {
	var got [][]string
	fake := func(_ context.Context, name string, args []string) error {
		got = append(got, append([]string{name}, args...))
		return nil
	}
	rc := Runc{Root: "/run/kontiner/runc", Run: fake}
	ctx := context.Background()

	if err := rc.Create(ctx, "inst-1", "/bundle"); err != nil {
		t.Fatal(err)
	}
	if err := rc.Start(ctx, "inst-1"); err != nil {
		t.Fatal(err)
	}
	if err := rc.Kill(ctx, "inst-1", "SIGTERM"); err != nil {
		t.Fatal(err)
	}
	if err := rc.Delete(ctx, "inst-1", true); err != nil {
		t.Fatal(err)
	}

	want := []string{
		"runc --root /run/kontiner/runc create --bundle /bundle inst-1",
		"runc --root /run/kontiner/runc start inst-1",
		"runc --root /run/kontiner/runc kill inst-1 SIGTERM",
		"runc --root /run/kontiner/runc delete --force inst-1",
	}
	if len(got) != len(want) {
		t.Fatalf("got %d invocations, want %d", len(got), len(want))
	}
	for i := range want {
		if line := strings.Join(got[i], " "); line != want[i] {
			t.Errorf("invocation %d = %q, want %q", i, line, want[i])
		}
	}
}

func TestListMissingRoot(t *testing.T) {
	r := Runc{Binary: "/nonexistent/runc", Root: filepath.Join(t.TempDir(), "absent")}
	ids, err := r.List(context.Background())
	if err != nil || len(ids) != 0 {
		t.Errorf("List = %v, %v", ids, err)
	}
}
