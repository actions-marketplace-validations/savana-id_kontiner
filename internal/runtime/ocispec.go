package runtime

// The structs below are the subset of the OCI runtime spec that Kontiner
// emits. Field names and JSON tags follow the runtime-spec so runc reads them.

// Spec is an OCI runtime configuration (config.json).
type Spec struct {
	Version  string   `json:"ociVersion"`
	Process  *Process `json:"process,omitempty"`
	Root     *Root    `json:"root,omitempty"`
	Hostname string   `json:"hostname,omitempty"`
	Mounts   []Mount  `json:"mounts,omitempty"`
	Hooks    *Hooks   `json:"hooks,omitempty"`
	Linux    *Linux   `json:"linux,omitempty"`
}

// Hooks are commands runc runs around the container's lifecycle.
type Hooks struct {
	// CreateRuntime hooks run in the runtime's (host) namespaces once the
	// container's namespaces exist and before its process starts; the
	// container state, with its pid, arrives on stdin.
	CreateRuntime []Hook `json:"createRuntime,omitempty"`
}

// Hook is one hook command; Args[0] is its argv[0].
type Hook struct {
	Path    string   `json:"path"`
	Args    []string `json:"args,omitempty"`
	Timeout *int     `json:"timeout,omitempty"`
}

// Process is the container's init process configuration.
type Process struct {
	Terminal        bool          `json:"terminal"`
	User            User          `json:"user"`
	Args            []string      `json:"args"`
	Env             []string      `json:"env,omitempty"`
	Cwd             string        `json:"cwd"`
	Capabilities    *Capabilities `json:"capabilities,omitempty"`
	NoNewPrivileges bool          `json:"noNewPrivileges"`
}

// User is the uid/gid the process runs as.
type User struct {
	UID            uint32   `json:"uid"`
	GID            uint32   `json:"gid"`
	AdditionalGids []uint32 `json:"additionalGids,omitempty"`
}

// Capabilities lists the Linux capabilities in each set.
type Capabilities struct {
	Bounding  []string `json:"bounding"`
	Effective []string `json:"effective"`
	Permitted []string `json:"permitted"`
}

// Root is the container root filesystem.
type Root struct {
	Path     string `json:"path"`
	Readonly bool   `json:"readonly"`
}

// Mount is a filesystem mount inside the container.
type Mount struct {
	Destination string   `json:"destination"`
	Type        string   `json:"type,omitempty"`
	Source      string   `json:"source,omitempty"`
	Options     []string `json:"options,omitempty"`
}

// Linux holds Linux-specific container configuration.
type Linux struct {
	Namespaces    []Namespace `json:"namespaces"`
	UIDMappings   []IDMapping `json:"uidMappings,omitempty"`
	GIDMappings   []IDMapping `json:"gidMappings,omitempty"`
	Resources     *Resources  `json:"resources,omitempty"`
	CgroupsPath   string      `json:"cgroupsPath,omitempty"`
	MaskedPaths   []string    `json:"maskedPaths,omitempty"`
	ReadonlyPaths []string    `json:"readonlyPaths,omitempty"`
	Seccomp       *Seccomp    `json:"seccomp,omitempty"`
}

// Seccomp is the OCI seccomp configuration.
type Seccomp struct {
	DefaultAction string        `json:"defaultAction"`
	Architectures []string      `json:"architectures,omitempty"`
	Syscalls      []SyscallRule `json:"syscalls,omitempty"`
}

// SyscallRule applies an action to named syscalls.
type SyscallRule struct {
	Names    []string `json:"names"`
	Action   string   `json:"action"`
	ErrnoRet *uint    `json:"errnoRet,omitempty"`
}

// Namespace is a Linux namespace the container enters or creates.
type Namespace struct {
	Type string `json:"type"`
	Path string `json:"path,omitempty"`
}

// IDMapping maps a range of container IDs onto host IDs.
type IDMapping struct {
	ContainerID uint32 `json:"containerID"`
	HostID      uint32 `json:"hostID"`
	Size        uint32 `json:"size"`
}

// Resources is the cgroup v2 resource limits.
type Resources struct {
	Memory *Memory `json:"memory,omitempty"`
	CPU    *CPU    `json:"cpu,omitempty"`
	Pids   *Pids   `json:"pids,omitempty"`
}

// Memory limits memory usage in bytes.
type Memory struct {
	Limit *int64 `json:"limit,omitempty"`
}

// CPU limits CPU time via quota/period in microseconds.
type CPU struct {
	Quota  *int64  `json:"quota,omitempty"`
	Period *uint64 `json:"period,omitempty"`
}

// Pids limits the number of processes.
type Pids struct {
	Limit int64 `json:"limit"`
}
