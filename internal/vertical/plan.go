package vertical

import (
	"errors"
	"fmt"
	"sort"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/scheduler"
)

// StepKind is how one instance is resized.
type StepKind string

const (
	// Rolling: stateless. Start the new-size instance on To, wait for
	// readiness, then stop the old one on From (one extra instance at a time).
	Rolling StepKind = "rolling-replace"
	// InPlace: single-writer. Stop the old instance, then start the new size
	// on the same node (brief downtime; the volume stays put).
	InPlace StepKind = "replace-in-place"
	// MoveThenReplace: single-writer whose node cannot fit the new size. Stop,
	// move the volumes to To (volume move operation), start the new size there.
	MoveThenReplace StepKind = "move-then-replace"
)

// Step resizes one instance.
type Step struct {
	Kind     StepKind
	Instance string
	From, To string
}

// Plan is a resize, checked for capacity before anything is stopped.
type Plan struct {
	Steps []Step
}

// ErrNoCapacity means the resize cannot complete; nothing should be stopped.
var ErrNoCapacity = errors.New("vertical: no capacity for the resized instance")

// Instance is a running instance of the workload.
type Instance struct {
	ID   string
	Node string
}

// Workload is what the planner needs to know about the workload being resized.
type Workload struct {
	Name        string
	Stateful    bool // single-writer: has volumes
	Volumes     []string
	VolumeBytes int64 // space the volumes need on a move destination
	Arch        string
	Selector    map[string]string
	Instances   []Instance
	Old         cluster.Resources // current per-replica requests
}

// PlanResize plans replacing every instance with one requesting newReq. It
// simulates each step against node allocations so that every step has room
// when it runs; if any step lacks capacity it returns ErrNoCapacity and no
// plan, so the caller never starts a drain it cannot finish.
func PlanResize(w Workload, newReq cluster.Resources, nodes []cluster.Node) (Plan, error) {
	if newReq.CPUMillis <= 0 || newReq.MemBytes <= 0 {
		return Plan{}, errors.New("vertical: new requests must be positive")
	}
	sim := make(map[string]*cluster.Node, len(nodes))
	for i := range nodes {
		n := nodes[i] // copy: the simulation must not change the caller's nodes
		sim[n.Name] = &n
	}
	for _, inst := range w.Instances {
		if sim[inst.Node] == nil {
			return Plan{}, fmt.Errorf("vertical: instance %s on unknown node %s", inst.ID, inst.Node)
		}
	}
	if w.Stateful {
		return planStateful(w, newReq, sim)
	}
	return planStateless(w, newReq, sim)
}

func release(n *cluster.Node, r cluster.Resources) {
	n.Allocated.CPUMillis -= r.CPUMillis
	n.Allocated.MemBytes -= r.MemBytes
}

func reserve(n *cluster.Node, r cluster.Resources) {
	n.Allocated.CPUMillis += r.CPUMillis
	n.Allocated.MemBytes += r.MemBytes
}

// sortedNames keeps placement deterministic: most free CPU first, then name.
func sortedNames(sim map[string]*cluster.Node) []string {
	names := make([]string, 0, len(sim))
	for name := range sim {
		names = append(names, name)
	}
	sort.Slice(names, func(i, j int) bool {
		a, b := sim[names[i]].Available(), sim[names[j]].Available()
		if a.CPUMillis != b.CPUMillis {
			return a.CPUMillis > b.CPUMillis
		}
		return names[i] < names[j]
	})
	return names
}

func planStateless(w Workload, newReq cluster.Resources, sim map[string]*cluster.Node) (Plan, error) {
	req := scheduler.Request{Resources: newReq, Arch: w.Arch, NodeSelector: w.Selector}
	var plan Plan
	for _, inst := range w.Instances {
		// Surge: the new instance needs room while the old one still runs.
		target, reasons := "", map[string]string{}
		for _, name := range sortedNames(sim) {
			if ok, why := scheduler.Fit(*sim[name], req); ok {
				target = name
				break
			} else {
				reasons[name] = why
			}
		}
		if target == "" {
			return Plan{}, fmt.Errorf("%w: replacement for %s: %v", ErrNoCapacity, inst.ID, reasons)
		}
		reserve(sim[target], newReq)
		release(sim[inst.Node], w.Old)
		plan.Steps = append(plan.Steps, Step{Kind: Rolling, Instance: inst.ID, From: inst.Node, To: target})
	}
	return plan, nil
}

func planStateful(w Workload, newReq cluster.Resources, sim map[string]*cluster.Node) (Plan, error) {
	var plan Plan
	for _, inst := range w.Instances {
		home := sim[inst.Node]
		// The old instance stops first, so its allocation is free for the new one.
		release(home, w.Old)
		inPlace := scheduler.Request{Resources: newReq, Arch: w.Arch, NodeSelector: w.Selector, RequiredVolumes: w.Volumes}
		if ok, _ := scheduler.Fit(*home, inPlace); ok {
			reserve(home, newReq)
			plan.Steps = append(plan.Steps, Step{Kind: InPlace, Instance: inst.ID, From: inst.Node, To: inst.Node})
			continue
		}
		moveReq := scheduler.Request{Resources: newReq, Arch: w.Arch, NodeSelector: w.Selector, DiskBytes: w.VolumeBytes}
		target, reasons := "", map[string]string{}
		for _, name := range sortedNames(sim) {
			if name == inst.Node {
				continue
			}
			if ok, why := scheduler.Fit(*sim[name], moveReq); ok {
				target = name
				break
			} else {
				reasons[name] = why
			}
		}
		if target == "" {
			_, why := scheduler.Fit(*home, inPlace)
			reasons[inst.Node] = why
			return Plan{}, fmt.Errorf("%w: %s fits neither its node nor a move target: %v", ErrNoCapacity, inst.ID, reasons)
		}
		reserve(sim[target], newReq)
		sim[target].FreeDiskBytes -= w.VolumeBytes
		plan.Steps = append(plan.Steps, Step{Kind: MoveThenReplace, Instance: inst.ID, From: inst.Node, To: target})
	}
	return plan, nil
}
