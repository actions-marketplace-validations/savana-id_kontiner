// Package instance models a worker instance's status, events, readiness
// probing, and cleanup after failure. These are the reporting and teardown
// primitives the agent uses; they are pure and tested, with runc/network
// interactions behind interfaces.
package instance

// Phase is the lifecycle phase of an instance.
type Phase string

const (
	// PhasePending means the instance is accepted but not yet starting.
	PhasePending Phase = "Pending"
	// PhaseStarting means rootfs/mounts/init are being set up.
	PhaseStarting Phase = "Starting"
	// PhaseRunning means the process is running but not yet ready.
	PhaseRunning Phase = "Running"
	// PhaseReady means the readiness probe has passed.
	PhaseReady Phase = "Ready"
	// PhaseFailed means the instance stopped abnormally.
	PhaseFailed Phase = "Failed"
	// PhaseStopped means the instance stopped as intended.
	PhaseStopped Phase = "Stopped"
)

// ExitStatus records how a process ended.
type ExitStatus struct {
	Exited bool   `json:"exited"`
	Code   int    `json:"code"`
	Signal string `json:"signal,omitempty"`
	// OOMKilled: the kernel killed a process of the instance for using more
	// memory than its limit, and the instance failed.
	OOMKilled bool `json:"oomKilled,omitempty"`
}

// Succeeded reports whether the process ended by itself with code 0.
func (x *ExitStatus) Succeeded() bool { return x != nil && x.Exited && x.Code == 0 }

// Status is the reported state of an instance.
type Status struct {
	WorkloadID string      `json:"workloadID"`
	InstanceID string      `json:"instanceID"`
	Phase      Phase       `json:"phase"`
	Ready      bool        `json:"ready"`
	Exit       *ExitStatus `json:"exit,omitempty"`
}

// Terminal reports whether the phase is an end state.
func (p Phase) Terminal() bool {
	return p == PhaseFailed || p == PhaseStopped
}
