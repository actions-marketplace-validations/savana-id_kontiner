package sdk

import "time"

// InstanceUsage is what an instance used at its worker's last report.
type InstanceUsage struct {
	// CPUCores and MemoryBytes are nil when they are not known: not measured
	// yet, not running, or last reported too long ago. An instance that uses
	// nothing has 0.
	CPUCores    *float64 `json:"cpuCores,omitempty"`
	MemoryBytes *uint64  `json:"memoryBytes,omitempty"`
	// ReportedAt is when the master got the report, by its clock.
	ReportedAt time.Time `json:"reportedAt"`
}
