// Package cluster holds the control plane's domain types shared by the
// scheduler and controller: nodes, resources, and generational assignments.
package cluster

import (
	"errors"
	"time"
)

// ErrInsufficientEvidence means an unfence was attempted without proof that the
// fenced node's instances were stopped and its volumes unmounted.
var ErrInsufficientEvidence = errors.New("cluster: insufficient fencing evidence")

// FenceInfo records why and what was fenced, so a later takeover can be checked
// against concrete evidence rather than a bare flag.
type FenceInfo struct {
	Epoch     uint64    `json:"epoch"`
	Instances []string  `json:"instances,omitempty"`
	Volumes   []string  `json:"volumes,omitempty"`
	At        time.Time `json:"at"`
}

// StopEvidence is proof that a fenced node's workload is truly stopped: the
// instances confirmed stopped, the volumes confirmed unmounted, and the method
// used ("stop" = graceful/agent-confirmed, "power" = power fencing, "storage" =
// storage fencing). It must cover everything FenceInfo recorded.
type StopEvidence struct {
	Method           string
	StoppedInstances []string
	UnmountedVolumes []string
}

func covers(have []string, need []string) bool {
	set := map[string]bool{}
	for _, h := range have {
		set[h] = true
	}
	for _, n := range need {
		if !set[n] {
			return false
		}
	}
	return true
}

// Satisfies reports whether the evidence proves every fenced instance stopped
// and every fenced volume unmounted, with a known method.
func (e StopEvidence) Satisfies(fi FenceInfo) bool {
	switch e.Method {
	case "stop", "power", "storage":
	default:
		return false
	}
	return covers(e.StoppedInstances, fi.Instances) && covers(e.UnmountedVolumes, fi.Volumes)
}

// Resources is a CPU (millicores) and memory (bytes) amount.
type Resources struct {
	CPUMillis int64 `json:"cpuMillis"`
	MemBytes  int64 `json:"memBytes"`
}

// Node is a worker as the scheduler sees it.
type Node struct {
	Name          string            `json:"name"`
	Arch          string            `json:"arch"` // e.g. amd64, arm64
	Labels        map[string]string `json:"labels,omitempty"`
	Cordoned      bool              `json:"cordoned"` // no new placement
	Draining      bool              `json:"draining"` // being emptied
	Fenced        bool              `json:"fenced"`   // isolated after a suspected failure
	FenceEpoch    uint64            `json:"fenceEpoch"`
	FenceInfo     *FenceInfo        `json:"fenceInfo,omitempty"`
	LastHeartbeat time.Time         `json:"lastHeartbeat,omitempty"`
	Allocatable   Resources         `json:"allocatable"`
	Allocated     Resources         `json:"allocated"`
	FreeDiskBytes int64             `json:"freeDiskBytes"`
	Volumes       []string          `json:"volumes,omitempty"` // named volumes present on this node
}

// Schedulable reports whether the node may take new placements.
func (n Node) Schedulable() bool {
	return !n.Cordoned && !n.Draining && !n.Fenced
}

// ValidToken reports whether a worker action carrying epoch is still current.
// A fenced node, or one presenting a stale epoch, is rejected: it must stop its
// instances and re-register at the new epoch before acting again. This is the
// fencing token that prevents a partitioned node from writing after its work
// has been rescheduled elsewhere.
func (n Node) ValidToken(epoch uint64) bool {
	return !n.Fenced && epoch == n.FenceEpoch
}

// Unhealthy reports whether the node has missed heartbeats past grace and is a
// candidate for fencing. A zero LastHeartbeat (never reported) is not treated
// as unhealthy here; callers gate on the node having been seen at least once.
func (n Node) Unhealthy(now time.Time, grace time.Duration) bool {
	if n.LastHeartbeat.IsZero() {
		return false
	}
	return now.Sub(n.LastHeartbeat) > grace
}

// Available is the allocatable resources minus what is already allocated.
func (n Node) Available() Resources {
	return Resources{
		CPUMillis: n.Allocatable.CPUMillis - n.Allocated.CPUMillis,
		MemBytes:  n.Allocatable.MemBytes - n.Allocated.MemBytes,
	}
}

// HasVolume reports whether the named volume is present on the node.
func (n Node) HasVolume(name string) bool {
	for _, v := range n.Volumes {
		if v == name {
			return true
		}
	}
	return false
}

// Assignment is the controller's instruction to a worker to run an instance.
// PlacementGeneration increases each time the placement changes; workers echo
// it in status, and the controller ignores status from older generations.
type Assignment struct {
	WorkloadID          string    `json:"workloadID"`
	InstanceID          string    `json:"instanceID"`
	Revision            string    `json:"revision"`
	PlacementGeneration uint64    `json:"placementGeneration"`
	Node                string    `json:"node"`
	ImageDigest         string    `json:"imageDigest"`
	Resources           Resources `json:"resources"`
	Volumes             []string  `json:"volumes,omitempty"`
}

// AcceptStatus reports whether a worker status tagged with statusGen should be
// accepted for the current placement generation. Only an exact match is
// accepted: an older generation is a stale or reconnecting agent acting on a
// superseded assignment, and a future generation should never occur because the
// controller alone assigns generations — so both are rejected. Callers must
// also confirm the worker and instance identity match the active assignment and
// re-validate the generation when persisting the status.
func AcceptStatus(currentGen, statusGen uint64) bool {
	return statusGen == currentGen
}
