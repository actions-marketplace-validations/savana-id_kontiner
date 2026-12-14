package preflight

import (
	"errors"
	"strings"
	"testing"
)

// fakeProber is a Prober configured entirely from maps.
type fakeProber struct {
	exists  map[string]bool
	files   map[string]string
	paths   map[string]string
	fsTypes map[string]int64
}

func (f fakeProber) Exists(path string) bool { return f.exists[path] }

func (f fakeProber) ReadFile(path string) (string, error) {
	v, ok := f.files[path]
	if !ok {
		return "", errors.New("no such file: " + path)
	}
	return v, nil
}

func (f fakeProber) LookPath(name string) (string, error) {
	v, ok := f.paths[name]
	if !ok {
		return "", errors.New("not found in PATH: " + name)
	}
	return v, nil
}

func (f fakeProber) FSType(path string) (int64, error) {
	v, ok := f.fsTypes[path]
	if !ok {
		return 0, errors.New("statfs failed: " + path)
	}
	return v, nil
}

// healthy returns a prober describing a fully compliant host.
func healthy() fakeProber {
	return fakeProber{
		exists: map[string]bool{
			"/run/systemd/system": true,
			"/var/lib/kontiner":   true,
		},
		files: map[string]string{
			"/sys/fs/cgroup/cgroup.controllers": "cpu io memory pids",
			"/proc/sys/net/ipv4/ip_forward":     "1",
		},
		paths: map[string]string{
			"runc":    "/usr/bin/runc",
			"btrfs":   "/usr/bin/btrfs",
			"ip":      "/usr/sbin/ip",
			"nft":     "/usr/sbin/nft",
			"nsenter": "/usr/bin/nsenter",
		},
		fsTypes: map[string]int64{
			"/var/lib/kontiner": btrfsSuperMagic,
		},
	}
}

// find returns the result for a named check.
func find(t *testing.T, results []Result, name string) Result {
	t.Helper()
	for _, r := range results {
		if r.Name == name {
			return r
		}
	}
	t.Fatalf("no result named %q", name)
	return Result{}
}

func TestRunHealthyHostAllPass(t *testing.T) {
	results := Run(healthy(), "/var/lib/kontiner")
	if HasFailures(results) {
		t.Fatalf("healthy host should not have failures: %+v", results)
	}
	for _, r := range results {
		if r.Status != Pass {
			t.Errorf("check %q = %s, want PASS (%s)", r.Name, r.Status, r.Detail)
		}
	}
}

func TestSystemdMissing(t *testing.T) {
	p := healthy()
	p.exists["/run/systemd/system"] = false
	r := find(t, Run(p, "/var/lib/kontiner"), "systemd")
	if r.Status != Fail {
		t.Errorf("systemd = %s, want FAIL", r.Status)
	}
	if r.Fix == "" {
		t.Error("expected a fix hint for failed systemd check")
	}
}

func TestCgroupV2NotMounted(t *testing.T) {
	p := healthy()
	delete(p.files, "/sys/fs/cgroup/cgroup.controllers")
	r := find(t, Run(p, "/var/lib/kontiner"), "cgroup v2")
	if r.Status != Fail {
		t.Errorf("cgroup v2 = %s, want FAIL", r.Status)
	}
}

func TestCgroupV2MissingControllersWarns(t *testing.T) {
	p := healthy()
	p.files["/sys/fs/cgroup/cgroup.controllers"] = "cpu io"
	r := find(t, Run(p, "/var/lib/kontiner"), "cgroup v2")
	if r.Status != Warn {
		t.Errorf("cgroup v2 = %s, want WARN", r.Status)
	}
}

func TestRuncMissing(t *testing.T) {
	p := healthy()
	delete(p.paths, "runc")
	r := find(t, Run(p, "/var/lib/kontiner"), "runc")
	if r.Status != Fail {
		t.Errorf("runc = %s, want FAIL", r.Status)
	}
}

func TestBtrfsToolMissing(t *testing.T) {
	p := healthy()
	delete(p.paths, "btrfs")
	r := find(t, Run(p, "/var/lib/kontiner"), "btrfs")
	if r.Status != Fail {
		t.Errorf("btrfs = %s, want FAIL", r.Status)
	}
}

func TestBtrfsDataDirMissingWarns(t *testing.T) {
	p := healthy()
	p.exists["/var/lib/kontiner"] = false
	r := find(t, Run(p, "/var/lib/kontiner"), "btrfs")
	if r.Status != Warn {
		t.Errorf("btrfs = %s, want WARN", r.Status)
	}
}

func TestBtrfsWrongFilesystem(t *testing.T) {
	p := healthy()
	p.fsTypes["/var/lib/kontiner"] = 0x58465342 // XFS magic
	r := find(t, Run(p, "/var/lib/kontiner"), "btrfs")
	if r.Status != Fail {
		t.Errorf("btrfs = %s, want FAIL", r.Status)
	}
}

func TestNetworkingNoIP(t *testing.T) {
	p := healthy()
	delete(p.paths, "ip")
	r := find(t, Run(p, "/var/lib/kontiner"), "networking")
	if r.Status != Fail {
		t.Errorf("networking = %s, want FAIL", r.Status)
	}
}

func TestNetworkingWithoutNftWarns(t *testing.T) {
	p := healthy()
	delete(p.paths, "nft")
	r := find(t, Run(p, "/var/lib/kontiner"), "networking")
	if r.Status != Warn || !strings.Contains(r.Detail, "nft") {
		t.Errorf("networking = %s %q, want WARN naming nft", r.Status, r.Detail)
	}
}

func TestNetworkingForwardingDisabledWarns(t *testing.T) {
	p := healthy()
	p.files["/proc/sys/net/ipv4/ip_forward"] = "0"
	r := find(t, Run(p, "/var/lib/kontiner"), "networking")
	if r.Status != Warn {
		t.Errorf("networking = %s, want WARN", r.Status)
	}
}

func TestStatusJSON(t *testing.T) {
	b, err := Fail.MarshalJSON()
	if err != nil {
		t.Fatal(err)
	}
	if string(b) != `"FAIL"` {
		t.Errorf("Fail JSON = %s, want \"FAIL\"", b)
	}
}
