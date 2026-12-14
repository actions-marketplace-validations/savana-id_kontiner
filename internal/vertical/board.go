package vertical

import (
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"
)

// Status is the latest recommendation for one workload.
type Status struct {
	Workload string
	At       time.Time
	Current  Resources
	Recommendation
}

// Board keeps the latest recommendation per workload for display (metrics,
// CLI). Safe for concurrent use.
type Board struct {
	mu sync.Mutex
	m  map[string]Status
}

// NewBoard returns an empty Board.
func NewBoard() *Board { return &Board{m: map[string]Status{}} }

// Set records a workload's latest recommendation.
func (b *Board) Set(s Status) {
	b.mu.Lock()
	b.m[s.Workload] = s
	b.mu.Unlock()
}

// Forget drops a workload (deleted, or no longer in verticalRecommend mode).
func (b *Board) Forget(workload string) {
	b.mu.Lock()
	delete(b.m, workload)
	b.mu.Unlock()
}

// Statuses returns all recommendations sorted by workload.
func (b *Board) Statuses() []Status {
	b.mu.Lock()
	defer b.mu.Unlock()
	out := make([]Status, 0, len(b.m))
	for _, s := range b.m {
		out = append(out, s)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Workload < out[j].Workload })
	return out
}

func cpuStr(m int64) string {
	if m == 0 {
		return "-"
	}
	return fmt.Sprintf("%dm", m)
}

func memStr(b int64) string {
	if b == 0 {
		return "-"
	}
	return fmt.Sprintf("%dMi", (b+mib-1)/mib)
}

// Format renders statuses as a table for `kontiner` output. "-" is unlimited.
func Format(statuses []Status) string {
	var sb strings.Builder
	fmt.Fprintf(&sb, "%-20s %-8s %-19s %-19s %-19s %-19s %s\n", "WORKLOAD", "ACTION",
		"CPU REQ (cur→rec)", "CPU LIM (cur→rec)", "MEM REQ (cur→rec)", "MEM LIM (cur→rec)", "REASON")
	for _, s := range statuses {
		action := "keep"
		switch {
		case !s.Sufficient:
			action = "wait"
		case s.Change:
			action = "resize"
		}
		pair := func(a, b string) string { return a + "→" + b }
		fmt.Fprintf(&sb, "%-20s %-8s %-19s %-19s %-19s %-19s %s\n", s.Workload, action,
			pair(cpuStr(s.Current.Requests.CPUMillis), cpuStr(s.Requests.CPUMillis)),
			pair(cpuStr(s.Current.Limits.CPUMillis), cpuStr(s.Limits.CPUMillis)),
			pair(memStr(s.Current.Requests.MemBytes), memStr(s.Requests.MemBytes)),
			pair(memStr(s.Current.Limits.MemBytes), memStr(s.Limits.MemBytes)),
			strings.Join(s.Reasons, "; "))
	}
	return sb.String()
}
