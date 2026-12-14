package runtime

import goruntime "runtime"

// deniedSyscalls fail with EPERM. A workload has no capabilities, so most
// already fail; denying them keeps the kernel surface small even inside a
// user namespace, where unshare would otherwise grant capabilities over new
// namespaces.
var deniedSyscalls = []string{
	// namespaces, mounts, and root changes
	"unshare", "setns", "mount", "umount", "umount2", "pivot_root", "chroot",
	"fsopen", "fsconfig", "fsmount", "fspick", "move_mount", "open_tree", "mount_setattr",
	// kernel modules, kexec, reboot, swap, accounting
	"init_module", "finit_module", "delete_module", "create_module", "query_module", "get_kernel_syms",
	"kexec_load", "kexec_file_load", "reboot", "swapon", "swapoff", "acct", "quotactl", "quotactl_fd",
	// keyrings, bpf, perf, userfaultfd, io_uring
	"keyctl", "add_key", "request_key", "bpf", "perf_event_open", "userfaultfd",
	"io_uring_setup", "io_uring_enter", "io_uring_register",
	// other processes and handles
	"ptrace", "process_vm_readv", "process_vm_writev", "kcmp", "open_by_handle_at", "name_to_handle_at",
	"lookup_dcookie",
	// clock, raw I/O, legacy
	"clock_settime", "clock_adjtime", "settimeofday", "adjtimex", "stime", "iopl", "ioperm",
	"syslog", "vhangup", "nfsservctl", "uselib", "ustat", "sysfs", "_sysctl",
}

var (
	errnoEPERM  uint = 1
	errnoENOSYS uint = 38
)

// DefaultSeccomp allows every syscall except deniedSyscalls (EPERM) and
// clone3 (ENOSYS, so libc falls back to clone).
func DefaultSeccomp() *Seccomp {
	var arches []string
	switch goruntime.GOARCH {
	case "amd64":
		arches = []string{"SCMP_ARCH_X86_64", "SCMP_ARCH_X86", "SCMP_ARCH_X32"}
	case "arm64":
		arches = []string{"SCMP_ARCH_AARCH64", "SCMP_ARCH_ARM"}
	}
	return &Seccomp{
		DefaultAction: "SCMP_ACT_ALLOW",
		Architectures: arches,
		Syscalls: []SyscallRule{
			{Names: append([]string(nil), deniedSyscalls...), Action: "SCMP_ACT_ERRNO", ErrnoRet: &errnoEPERM},
			{Names: []string{"clone3"}, Action: "SCMP_ACT_ERRNO", ErrnoRet: &errnoENOSYS},
		},
	}
}
