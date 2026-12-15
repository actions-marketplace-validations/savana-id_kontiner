// Package preflight checks that a Linux host meets Kontiner worker
// requirements: systemd, a cgroup v2 unified hierarchy, the runc runtime,
// Btrfs tooling, and basic networking. Checks run against a Prober so they
// are testable without touching the host they inspect.
package preflight

import (
	"fmt"
	"strings"
)

// Status is the outcome of a single check.
type Status int

const (
	// Pass means the requirement is satisfied.
	Pass Status = iota
	// Warn means the host is usable but something should be addressed.
	Warn
	// Fail means the requirement is not met and the worker cannot run.
	Fail
)

func (s Status) String() string {
	switch s {
	case Pass:
		return "PASS"
	case Warn:
		return "WARN"
	case Fail:
		return "FAIL"
	default:
		return "UNKNOWN"
	}
}

// MarshalJSON renders the status as its string form.
func (s Status) MarshalJSON() ([]byte, error) {
	return []byte(`"` + s.String() + `"`), nil
}

// Result is the outcome of one named check.
type Result struct {
	Name   string `json:"name"`
	Status Status `json:"status"`
	Detail string `json:"detail"`
	Fix    string `json:"fix,omitempty"`
}

// Prober abstracts host inspection so checks can be unit tested.
type Prober interface {
	// Exists reports whether a path exists.
	Exists(path string) bool
	// ReadFile returns the trimmed contents of a file.
	ReadFile(path string) (string, error)
	// LookPath resolves an executable in PATH.
	LookPath(name string) (string, error)
	// FSType returns the statfs magic for the filesystem containing path.
	FSType(path string) (int64, error)
}

// btrfsSuperMagic is the statfs f_type of a Btrfs filesystem.
const btrfsSuperMagic int64 = 0x9123683E

// Run executes every check and returns the results in a stable order.
func Run(p Prober, dataDir string) []Result {
	checks := []func(Prober) Result{
		checkSystemd,
		checkCgroupV2,
		checkRunc,
		checkBtrfs(dataDir),
		checkNetworking,
	}
	out := make([]Result, 0, len(checks))
	for _, c := range checks {
		out = append(out, c(p))
	}
	return out
}

// HasFailures reports whether any result is a Fail.
func HasFailures(results []Result) bool {
	for _, r := range results {
		if r.Status == Fail {
			return true
		}
	}
	return false
}

func checkSystemd(p Prober) Result {
	r := Result{Name: "systemd"}
	if p.Exists("/run/systemd/system") {
		r.Status = Pass
		r.Detail = "host booted with systemd"
		return r
	}
	r.Status = Fail
	r.Detail = "/run/systemd/system not found"
	r.Fix = "boot the host with systemd as init"
	return r
}

func checkCgroupV2(p Prober) Result {
	r := Result{Name: "cgroup v2"}
	controllers, err := p.ReadFile("/sys/fs/cgroup/cgroup.controllers")
	if err != nil {
		r.Status = Fail
		r.Detail = "unified cgroup v2 hierarchy not mounted at /sys/fs/cgroup"
		r.Fix = "enable the unified cgroup v2 hierarchy (systemd.unified_cgroup_hierarchy=1)"
		return r
	}
	have := strings.Fields(controllers)
	if missing := missingControllers(have, []string{"cpu", "memory", "pids"}); len(missing) > 0 {
		r.Status = Warn
		r.Detail = "missing delegated controllers: " + strings.Join(missing, ", ")
		r.Fix = "delegate the cpu, memory, and pids controllers to the worker subtree"
		return r
	}
	r.Status = Pass
	r.Detail = "controllers: " + strings.Join(have, " ")
	return r
}

func checkRunc(p Prober) Result {
	r := Result{Name: "runc"}
	path, err := p.LookPath("runc")
	if err != nil {
		r.Status = Fail
		r.Detail = "runc not found in PATH"
		r.Fix = "install runc (OCI runtime)"
		return r
	}
	r.Status = Pass
	r.Detail = path
	return r
}

func checkBtrfs(dataDir string) func(Prober) Result {
	return func(p Prober) Result {
		r := Result{Name: "btrfs"}
		path, err := p.LookPath("btrfs")
		if err != nil {
			r.Status = Fail
			r.Detail = "btrfs tool not found in PATH"
			r.Fix = "install btrfs-progs"
			return r
		}
		if !p.Exists(dataDir) {
			r.Status = Warn
			r.Detail = fmt.Sprintf("btrfs tool at %s; data dir %s does not exist yet", path, dataDir)
			r.Fix = fmt.Sprintf("create %s on a btrfs filesystem", dataDir)
			return r
		}
		magic, err := p.FSType(dataDir)
		if err != nil {
			r.Status = Warn
			r.Detail = fmt.Sprintf("btrfs tool at %s; cannot determine filesystem type of %s: %v", path, dataDir, err)
			return r
		}
		if magic != btrfsSuperMagic {
			r.Status = Fail
			r.Detail = fmt.Sprintf("%s is not on a btrfs filesystem", dataDir)
			r.Fix = fmt.Sprintf("mount a btrfs filesystem at %s", dataDir)
			return r
		}
		r.Status = Pass
		r.Detail = fmt.Sprintf("%s on btrfs (tool at %s)", dataDir, path)
		return r
	}
}

func checkNetworking(p Prober) Result {
	r := Result{Name: "networking"}
	ipPath, err := p.LookPath("ip")
	if err != nil {
		r.Status = Fail
		r.Detail = "ip command (iproute2) not found in PATH"
		r.Fix = "install iproute2"
		return r
	}
	// The instance network (kontiner0 bridge, firewall, veth into each
	// container) also needs nft and nsenter; without them a worker still
	// runs instances with --network=false.
	var missing []string
	for _, tool := range []string{"nft", "nsenter"} {
		if _, err := p.LookPath(tool); err != nil {
			missing = append(missing, tool)
		}
	}
	if len(missing) > 0 {
		r.Status = Warn
		r.Detail = fmt.Sprintf("iproute2 at %s; %s not found: instances get no internal IP", ipPath, strings.Join(missing, ", "))
		r.Fix = "install nftables and util-linux (or run the worker with --network=false)"
		return r
	}
	if fwd, err := p.ReadFile("/proc/sys/net/ipv4/ip_forward"); err == nil && strings.TrimSpace(fwd) != "1" {
		r.Status = Warn
		r.Detail = fmt.Sprintf("iproute2 at %s; IPv4 forwarding disabled", ipPath)
		r.Fix = "enable net.ipv4.ip_forward=1: instances need it to reach other workers and the outside"
		return r
	}
	r.Status = Pass
	r.Detail = fmt.Sprintf("iproute2 at %s, nft, nsenter; IPv4 forwarding enabled", ipPath)
	return r
}

func missingControllers(have, want []string) []string {
	set := make(map[string]bool, len(have))
	for _, h := range have {
		set[h] = true
	}
	var missing []string
	for _, w := range want {
		if !set[w] {
			missing = append(missing, w)
		}
	}
	return missing
}
