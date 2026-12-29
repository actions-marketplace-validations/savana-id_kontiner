// Package cluster holds the control plane's domain types shared by the
// scheduler and controller: nodes, resources, and generational assignments.
package cluster

import (
	"errors"
	"fmt"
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

const SystemWorkerName = "master-worker-node"

// Node is a worker as the scheduler sees it.
type Node struct {
	Name          string            `json:"name"`
	SystemWorker  bool              `json:"systemWorker,omitempty"`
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
	// DiskPressure is reported by the worker when free disk is below its
	// threshold: no new placement or move staging lands on the node.
	// AgentVersion is the worker agent's build version, checked against the
	// master's on enrollment and whenever the agent reconnects.
	AgentVersion string `json:"agentVersion,omitempty"`
	// Address is the IP or DNS name other nodes and the ingress use to reach
	// instance ports on this worker, as the agent reports it.
	Address      string   `json:"address,omitempty"`
	DiskPressure bool     `json:"diskPressure,omitempty"`
	Volumes      []string `json:"volumes,omitempty"` // named volumes present on this node
	// StopProof is the evidence accepted at the last unfence.
	StopProof *StopProof `json:"stopProof,omitempty"`
	// Features are the protocol features the agent reported last (see
	// FeatureRestoreHold).
	Features []string `json:"features,omitempty"`
	// Usage is of the last report (LastHeartbeat); nil from an agent that
	// does not measure it.
	Usage *NodeUsage `json:"usage,omitempty"`
	// VolumeUsage is of the last report, by volume name. A volume that
	// nothing measures is missing.
	VolumeUsage map[string]VolumeUsage `json:"volumeUsage,omitempty"`
}

// VolumeUsage is what a volume uses and may use, by the quota of its
// filesystem. It says nothing about the free space of the node, which every
// volume there shares.
type VolumeUsage struct {
	// UsedBytes is nil when it is not measured. An empty volume can have 0.
	UsedBytes *uint64 `json:"usedBytes,omitempty"`
	// LimitBytes is the volume's own limit. When it is nil, Unlimited says
	// that there is none; without that, it is not known.
	LimitBytes *uint64 `json:"limitBytes,omitempty"`
	Unlimited  bool    `json:"unlimited,omitempty"`
}

// NodeUsage is what the whole host uses, with what runs beside Kontiner.
type NodeUsage struct {
	// CPUCores is over the agent's last interval; nil until it has a rate.
	// A host that does nothing has 0.
	CPUCores    *float64 `json:"cpuCores,omitempty"`
	MemoryBytes *uint64  `json:"memoryBytes,omitempty"`
	// Capacity is all CPU and memory of the host. Allocatable is the part
	// that instances may reserve.
	Capacity Resources `json:"capacity"`
	// DiskBytes is the size of the filesystem that FreeDiskBytes is of.
	DiskBytes int64 `json:"diskBytes,omitempty"`
}

// FeatureRestoreHold is reported by an agent that honours the hold after a
// control-plane restore: it does not start a held instance with volumes and
// does not delete volume copies while the hold lasts.
const FeatureRestoreHold = "restore-hold"

// FeatureVolumeMove is reported by an agent that can send its volumes to
// another worker and receive them (they are on Btrfs).
const FeatureVolumeMove = "volume-move"

// HasFeature reports whether the agent reported feature f.
func (n Node) HasFeature(f string) bool {
	for _, x := range n.Features {
		if x == f {
			return true
		}
	}
	return false
}

// StopProof is the stop evidence accepted when the node was last unfenced:
// proof that these instances were stopped and these volumes unmounted while
// the node was fenced at Epoch.
type StopProof struct {
	Epoch     uint64   `json:"epoch"`
	Method    string   `json:"method"`
	Instances []string `json:"instances,omitempty"`
	Volumes   []string `json:"volumes,omitempty"`
}

// Proves reports whether the proof covers the instance and all its volumes.
func (p *StopProof) Proves(instance string, volumes []string) bool {
	return p != nil && covers(p.Instances, []string{instance}) && covers(p.Volumes, volumes)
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

// DefaultHeartbeatGrace is how long after its last heartbeat a node still
// counts as live (workers report every 2s by default).
const DefaultHeartbeatGrace = 30 * time.Second

// Live reports whether the node has reported within grace of now; if not,
// why. A node that never reported (joined, but its agent never ran with the
// identity) is not live.
func (n Node) Live(now time.Time, grace time.Duration) (bool, string) {
	if n.LastHeartbeat.IsZero() {
		return false, "node has not reported since it joined"
	}
	if age := now.Sub(n.LastHeartbeat); age > grace {
		return false, fmt.Sprintf("no heartbeat for %s", age.Round(time.Second))
	}
	return true, ""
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
	// VolumeGenerations holds, for volumes that were ever moved, the
	// generation of the authoritative ownership record at placement. The
	// worker mounts only a local copy of exactly that generation, and never
	// creates such a volume empty.
	VolumeGenerations map[string]uint64 `json:"volumeGenerations,omitempty"`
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
