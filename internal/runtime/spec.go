// Package runtime builds OCI runtime specs with Kontiner's secure defaults and
// drives runc to create, start, and remove containers. Spec building and
// command construction are pure and tested; running containers needs root and
// runc, which is reached through an injectable runner.
package runtime

import "errors"

// defaultCPUPeriod is the cgroup v2 CPU accounting period in microseconds.
const defaultCPUPeriod uint64 = 100000

// Options describes a container to run. Resource values are numeric so this
// package does not depend on manifest parsing.
type Options struct {
	ID             string
	RootfsPath     string
	Args           []string
	Env            []string
	Cwd            string
	Hostname       string
	UID            uint32
	GID            uint32
	ReadonlyRootfs bool
	MemoryBytes    int64    // 0 = unset
	MilliCPU       int64    // 0 = unset
	PidsLimit      int64    // 0 = unset
	Capabilities   []string // nil = drop all
	CgroupsPath    string
	UserNS         *IDMap  // non-nil adds a user namespace with this mapping
	Mounts         []Mount // extra mounts (volumes), after the defaults
	// CreateRuntime hooks (the instance network) run before the process.
	CreateRuntime []Hook
}

// IDMap maps container IDs starting at 0 onto host IDs for a user namespace.
type IDMap struct {
	HostUID uint32
	HostGID uint32
	Size    uint32
}

// BuildSpec produces an OCI runtime spec applying Kontiner's defaults:
// non-root process, minimal capabilities, no_new_privs, a seccomp denylist,
// PID/IPC/UTS/mount/network/cgroup namespaces, cgroup v2 resource limits, and masked/read-only paths.
func BuildSpec(o Options) (*Spec, error) {
	if o.ID == "" {
		return nil, errors.New("spec: empty container ID")
	}
	if o.RootfsPath == "" {
		return nil, errors.New("spec: empty rootfs path")
	}
	if len(o.Args) == 0 {
		return nil, errors.New("spec: empty args")
	}

	cwd := o.Cwd
	if cwd == "" {
		cwd = "/"
	}
	env := o.Env
	if env == nil {
		env = []string{"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin"}
	}
	caps := o.Capabilities
	if caps == nil {
		caps = []string{}
	}

	process := &Process{
		Terminal:        false,
		User:            User{UID: o.UID, GID: o.GID},
		Args:            o.Args,
		Env:             env,
		Cwd:             cwd,
		Capabilities:    &Capabilities{Bounding: caps, Effective: caps, Permitted: caps},
		NoNewPrivileges: true,
	}

	linux := &Linux{
		Namespaces: []Namespace{
			{Type: "pid"},
			{Type: "ipc"},
			{Type: "uts"},
			{Type: "mount"},
			{Type: "network"},
			{Type: "cgroup"},
		},
		Resources:     buildResources(o),
		CgroupsPath:   o.CgroupsPath,
		MaskedPaths:   defaultMaskedPaths(),
		ReadonlyPaths: defaultReadonlyPaths(),
		Seccomp:       DefaultSeccomp(),
	}
	if o.UserNS != nil {
		linux.Namespaces = append(linux.Namespaces, Namespace{Type: "user"})
		linux.UIDMappings = []IDMapping{{ContainerID: 0, HostID: o.UserNS.HostUID, Size: o.UserNS.Size}}
		linux.GIDMappings = []IDMapping{{ContainerID: 0, HostID: o.UserNS.HostGID, Size: o.UserNS.Size}}
	}

	var hooks *Hooks
	if len(o.CreateRuntime) > 0 {
		hooks = &Hooks{CreateRuntime: o.CreateRuntime}
	}
	return &Spec{
		Version:  "1.0.2",
		Process:  process,
		Root:     &Root{Path: o.RootfsPath, Readonly: o.ReadonlyRootfs},
		Hostname: o.Hostname,
		Mounts:   append(defaultMounts(), o.Mounts...),
		Hooks:    hooks,
		Linux:    linux,
	}, nil
}

func buildResources(o Options) *Resources {
	var r Resources
	set := false
	if o.MemoryBytes > 0 {
		limit := o.MemoryBytes
		r.Memory = &Memory{Limit: &limit}
		set = true
	}
	if o.MilliCPU > 0 {
		period := defaultCPUPeriod
		quota := o.MilliCPU * int64(period) / 1000
		r.CPU = &CPU{Quota: &quota, Period: &period}
		set = true
	}
	if o.PidsLimit > 0 {
		r.Pids = &Pids{Limit: o.PidsLimit}
		set = true
	}
	if !set {
		return nil
	}
	return &r
}

func defaultMounts() []Mount {
	return []Mount{
		{Destination: "/proc", Type: "proc", Source: "proc"},
		{Destination: "/dev", Type: "tmpfs", Source: "tmpfs", Options: []string{"nosuid", "strictatime", "mode=755", "size=65536k"}},
		{Destination: "/dev/pts", Type: "devpts", Source: "devpts", Options: []string{"nosuid", "noexec", "newinstance", "ptmxmode=0666", "mode=0620", "gid=5"}},
		{Destination: "/dev/shm", Type: "tmpfs", Source: "shm", Options: []string{"nosuid", "noexec", "nodev", "mode=1777", "size=65536k"}},
		{Destination: "/dev/mqueue", Type: "mqueue", Source: "mqueue", Options: []string{"nosuid", "noexec", "nodev"}},
		{Destination: "/sys", Type: "sysfs", Source: "sysfs", Options: []string{"nosuid", "noexec", "nodev", "ro"}},
		{Destination: "/sys/fs/cgroup", Type: "cgroup", Source: "cgroup", Options: []string{"nosuid", "noexec", "nodev", "relatime", "ro"}},
	}
}

func defaultMaskedPaths() []string {
	return []string{
		"/proc/asound",
		"/proc/acpi",
		"/proc/kcore",
		"/proc/keys",
		"/proc/latency_stats",
		"/proc/timer_list",
		"/proc/timer_stats",
		"/proc/sched_debug",
		"/proc/scsi",
		"/sys/firmware",
	}
}

func defaultReadonlyPaths() []string {
	return []string{
		"/proc/bus",
		"/proc/fs",
		"/proc/irq",
		"/proc/sys",
		"/proc/sysrq-trigger",
	}
}
