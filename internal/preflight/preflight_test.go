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

// ufwHost is a healthy host with ufw enabled and the rules install.sh adds.
func ufwHost() fakeProber {
	p := healthy()
	p.files["/etc/ufw/ufw.conf"] = "# /etc/ufw/ufw.conf\nENABLED=yes\nLOGLEVEL=low"
	p.files["/etc/ufw/user.rules"] = `*filter
### tuple ### allow any 53 0.0.0.0/0 any 0.0.0.0/0 in_kontiner0
-A ufw-user-input -i kontiner0 -p tcp --dport 53 -j ACCEPT
-A ufw-user-input -i kontiner0 -p udp --dport 53 -j ACCEPT
### tuple ### route:allow any any 0.0.0.0/0 any 0.0.0.0/0 in_kontiner0
-A ufw-user-forward -i kontiner0 -j ACCEPT
### tuple ### route:allow any any 0.0.0.0/0 any 0.0.0.0/0 out_kontiner0
-A ufw-user-forward -o kontiner0 -j ACCEPT
COMMIT`
	p.files["/etc/ufw/before.rules"] = "*filter\n# kontiner: IP-in-IP\n-A ufw-before-input -p 4 -j ACCEPT\nCOMMIT"
	return p
}

func TestFirewallWithoutUfwPasses(t *testing.T) {
	r := find(t, Run(healthy(), "/var/lib/kontiner"), "firewall")
	if r.Status != Pass {
		t.Errorf("firewall = %s %q, want PASS", r.Status, r.Detail)
	}
	p := ufwHost()
	p.files["/etc/ufw/ufw.conf"] = "ENABLED=no"
	delete(p.files, "/etc/ufw/user.rules")
	if r := find(t, Run(p, "/var/lib/kontiner"), "firewall"); r.Status != Pass {
		t.Errorf("disabled ufw: firewall = %s %q, want PASS", r.Status, r.Detail)
	}
}

func TestFirewallUfwWithRulesPasses(t *testing.T) {
	r := find(t, Run(ufwHost(), "/var/lib/kontiner"), "firewall")
	if r.Status != Pass {
		t.Errorf("firewall = %s %q, want PASS", r.Status, r.Detail)
	}
	// A source-restricted IP-in-IP rule also counts.
	p := ufwHost()
	p.files["/etc/ufw/before.rules"] = "-A ufw-before-input -p 4 -s 192.168.13.2 -j ACCEPT"
	if r := find(t, Run(p, "/var/lib/kontiner"), "firewall"); r.Status != Pass {
		t.Errorf("source-restricted IP-in-IP: firewall = %s %q, want PASS", r.Status, r.Detail)
	}
}

// The default ufw setup: DNS to the bridge, forwarding, and IP-in-IP are
// all dropped, which a worker shows as EAI_AGAIN inside every instance.
func TestFirewallUfwWithoutRulesWarns(t *testing.T) {
	p := ufwHost()
	p.files["/etc/ufw/user.rules"] = "*filter\n-A ufw-user-input -p tcp --dport 22 -j ACCEPT\nCOMMIT"
	p.files["/etc/ufw/before.rules"] = "*filter\n# -A ufw-before-input -p 4 -j ACCEPT\nCOMMIT"
	r := find(t, Run(p, "/var/lib/kontiner"), "firewall")
	if r.Status != Warn {
		t.Fatalf("firewall = %s, want WARN", r.Status)
	}
	for _, want := range []string{"instance DNS", "traffic out of instances", "traffic into instances", "IP-in-IP"} {
		if !strings.Contains(r.Detail, want) {
			t.Errorf("detail %q does not name %q", r.Detail, want)
		}
	}
	if !strings.Contains(r.Fix, "ufw allow in on kontiner0 to any port 53") || !strings.Contains(r.Fix, "ufw route allow out on kontiner0") {
		t.Errorf("fix %q lacks the ufw commands", r.Fix)
	}
	if HasFailures([]Result{r}) {
		t.Error("a firewall finding must not fail preflight")
	}
}

func TestFirewallUfwRulesUnreadableWarns(t *testing.T) {
	p := ufwHost()
	delete(p.files, "/etc/ufw/user.rules")
	r := find(t, Run(p, "/var/lib/kontiner"), "firewall")
	if r.Status != Warn || !strings.Contains(r.Fix, "as root") {
		t.Errorf("firewall = %s %q / %q, want WARN asking for root", r.Status, r.Detail, r.Fix)
	}
}
