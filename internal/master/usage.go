package master

import (
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
)

// InstanceUsage is what an instance used at its worker's last report.
type InstanceUsage struct {
	// CPUCores and MemoryBytes are nil when they are not known: not measured
	// yet, not running, or reported longer than HeartbeatGrace ago. An
	// instance that uses nothing has 0.
	CPUCores    *float64 `json:"cpuCores,omitempty"`
	MemoryBytes *uint64  `json:"memoryBytes,omitempty"`
	// ReportedAt is by the master's clock.
	ReportedAt time.Time `json:"reportedAt"`
}

// usage returns what a uses, or nil before its worker first reported it.
func usage(a Assignment, nodes map[string]cluster.Node, now time.Time) *InstanceUsage {
	if a.Status == nil || a.Status.PlacementGeneration != a.PlacementGeneration {
		return nil
	}
	u := &InstanceUsage{ReportedAt: a.Status.ReportedAt}
	if s := trusted(a, nodes); s != nil && !s.Phase.Terminal() && now.Sub(s.ReportedAt) <= HeartbeatGrace {
		u.CPUCores, u.MemoryBytes = s.CPUCores, s.MemoryBytes
	}
	return u
}
