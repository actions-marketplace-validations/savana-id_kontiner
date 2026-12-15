// Package scheduler places workload replicas onto worker nodes. It considers
// resource requests, CPU architecture, labels, cordon/drain status, free disk,
// and named-volume locality, and spreads stateless replicas across nodes.
// Nodes that cannot take a replica are reported with a reason.
package scheduler

import (
	"fmt"
	"sort"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
)

// Request describes what a workload replica needs.
type Request struct {
	Resources       cluster.Resources
	SystemOnly      bool              // use only the dedicated system worker
	Arch            string            // required CPU arch; empty = any
	NodeSelector    map[string]string // required node labels
	RequiredVolumes []string          // named volumes that pin placement
	// VolumeOwners names, for volumes that were ever moved, the node the
	// authoritative ownership record assigns them to: only that node may
	// take the replica, whatever copies other nodes still report.
	VolumeOwners map[string]string
	DiskBytes    int64 // scratch/disk headroom required
	// Now, when set, requires a node to have reported within
	// HeartbeatGrace (cluster.DefaultHeartbeatGrace when zero).
	Now            time.Time
	HeartbeatGrace time.Duration
}

// Fit reports whether a node can take a replica of req, and if not, why.
func Fit(n cluster.Node, req Request) (bool, string) {
	if req.SystemOnly && !n.SystemWorker {
		return false, "requires the dedicated system worker"
	}
	if !req.SystemOnly && n.SystemWorker {
		return false, "reserved for system Boxes"
	}
	if n.Fenced {
		return false, "node is fenced"
	}
	if !req.Now.IsZero() {
		grace := req.HeartbeatGrace
		if grace <= 0 {
			grace = cluster.DefaultHeartbeatGrace
		}
		if ok, why := n.Live(req.Now, grace); !ok {
			return false, why
		}
	}
	if n.Cordoned {
		return false, "node is cordoned"
	}
	if n.Draining {
		return false, "node is draining"
	}
	if n.DiskPressure {
		return false, "node is under disk pressure"
	}
	if req.Arch != "" && n.Arch != req.Arch {
		return false, fmt.Sprintf("arch mismatch: need %s, node is %s", req.Arch, n.Arch)
	}
	for k, v := range req.NodeSelector {
		if n.Labels[k] != v {
			return false, fmt.Sprintf("label %s=%s not satisfied (node has %q)", k, v, n.Labels[k])
		}
	}
	for _, vol := range req.RequiredVolumes {
		if owner, ok := req.VolumeOwners[vol]; ok && owner != n.Name {
			return false, fmt.Sprintf("volume %q is owned by %s", vol, owner)
		}
		if !n.HasVolume(vol) {
			return false, fmt.Sprintf("volume %q not present on node", vol)
		}
	}
	avail := n.Available()
	if avail.CPUMillis < req.Resources.CPUMillis {
		return false, fmt.Sprintf("insufficient cpu: need %dm, have %dm", req.Resources.CPUMillis, avail.CPUMillis)
	}
	if avail.MemBytes < req.Resources.MemBytes {
		return false, fmt.Sprintf("insufficient memory: need %d, have %d bytes", req.Resources.MemBytes, avail.MemBytes)
	}
	if n.FreeDiskBytes < req.DiskBytes {
		return false, fmt.Sprintf("insufficient disk: need %d, have %d bytes", req.DiskBytes, n.FreeDiskBytes)
	}
	return true, ""
}

// Unschedulable records a replica that could not be placed, with the reason
// each node rejected it.
type Unschedulable struct {
	Replica int
	Reasons map[string]string // node name -> reason
}

// Result is the outcome of scheduling.
type Result struct {
	Placements    []string // node name per placed replica, in order
	Unschedulable []Unschedulable
}

// Schedule places replicas of req across nodes. It spreads replicas by
// preferring the fit node currently holding the fewest of this workload's
// replicas, breaking ties by most available CPU then node name. Capacity is
// accounted as replicas are placed. Unplaceable replicas are reported with
// per-node reasons.
func Schedule(req Request, replicas int, nodes []cluster.Node) Result {
	// Work on copies so the caller's nodes are not mutated.
	work := make([]cluster.Node, len(nodes))
	copy(work, nodes)
	placedCount := make([]int, len(work))

	var res Result
	for r := 0; r < replicas; r++ {
		best := -1
		reasons := map[string]string{}
		for i := range work {
			if ok, why := Fit(work[i], req); !ok {
				reasons[work[i].Name] = why
				continue
			}
			if best == -1 || better(work[i], placedCount[i], work[best], placedCount[best]) {
				best = i
			}
		}
		if best == -1 {
			res.Unschedulable = append(res.Unschedulable, Unschedulable{Replica: r, Reasons: reasons})
			continue
		}
		res.Placements = append(res.Placements, work[best].Name)
		work[best].Allocated.CPUMillis += req.Resources.CPUMillis
		work[best].Allocated.MemBytes += req.Resources.MemBytes
		placedCount[best]++
	}
	return res
}

// better reports whether candidate (a) is a better placement than the current
// best (b): fewer replicas already placed, then more available CPU, then lower
// node name for determinism.
func better(a cluster.Node, aCount int, b cluster.Node, bCount int) bool {
	if aCount != bCount {
		return aCount < bCount
	}
	ac, bc := a.Available().CPUMillis, b.Available().CPUMillis
	if ac != bc {
		return ac > bc
	}
	return a.Name < b.Name
}

// NodeNames returns the sorted names of nodes (helper for callers/tests).
func NodeNames(nodes []cluster.Node) []string {
	names := make([]string, len(nodes))
	for i, n := range nodes {
		names[i] = n.Name
	}
	sort.Strings(names)
	return names
}
