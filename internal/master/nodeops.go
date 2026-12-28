package master

import (
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/store"
)

// DrainStatus is what is left on a draining node.
type DrainStatus struct {
	Node     string `json:"node"`
	Draining bool   `json:"draining"`
	// Remaining lists the instances still assigned to the node (not
	// stopping), with why each is still there.
	Remaining []DrainRemaining `json:"remaining"`
	// Done is true when nothing that can be evicted is left.
	Done bool `json:"done"`
	// Operations are the converge operations the drain started.
	Operations []string `json:"operations,omitempty"`
}

// DrainRemaining is one instance still on a draining node.
type DrainRemaining struct {
	Instance string `json:"instance"`
	Box      string `json:"box"`
	Workload string `json:"workload"`
	// Blocked says why it cannot be evicted (a workload with volumes stays
	// on the node holding them until volume moves exist); empty means it
	// is being replaced elsewhere.
	Blocked string `json:"blocked,omitempty"`
}

// BlockedByVolumes is the reason a stateful instance stays on a draining or
// fenced node: its volumes live there.
const BlockedByVolumes = "uses volumes on this node; move them first (volume move, KON-2.5) or uncordon"

// DrainNode marks the node draining (unschedulable) and starts a converge
// operation for every Box with an instance on it: the controller replaces
// stateless instances on other nodes, then stops them here. Instances with
// volumes stay (single writer, data is local) and are reported as blocked.
func (m *Master) DrainNode(name, caller string) (DrainStatus, error) {
	if _, err := m.changeNode(func() (cluster.Node, error) { return m.Nodes.SetDrain(name, true) }); err != nil {
		return DrainStatus{}, err
	}
	return m.startDrain(name, caller)
}

// changeNode makes a change of whether a node takes instances under the
// placement lock: see setDrainAt.
func (m *Master) changeNode(change func() (cluster.Node, error)) (cluster.Node, error) {
	m.sched.Lock()
	defer m.sched.Unlock()
	return change()
}

// CordonNode keeps new instances off a node.
func (m *Master) CordonNode(name string) (cluster.Node, error) {
	return m.changeNode(func() (cluster.Node, error) { return m.Nodes.Cordon(name) })
}

// UncordonNode ends a cordon and a drain.
func (m *Master) UncordonNode(name string) (cluster.Node, error) {
	return m.changeNode(func() (cluster.Node, error) { return m.Nodes.Uncordon(name) })
}

func (m *Master) startDrain(name, caller string) (DrainStatus, error) {
	ops, err := m.reconvergeNode(name, caller)
	if err != nil {
		return DrainStatus{}, err
	}
	st, err := m.DrainStatus(name)
	st.Operations = ops
	return st, err
}

// DrainStatus reports the instances still on a node.
func (m *Master) DrainStatus(name string) (DrainStatus, error) {
	n, err := m.Nodes.Get(name)
	if err != nil {
		return DrainStatus{}, err
	}
	as, err := m.NodeAssignments(name)
	if err != nil {
		return DrainStatus{}, err
	}
	st := DrainStatus{Node: name, Draining: n.Draining, Remaining: []DrainRemaining{}, Done: true}
	for _, a := range as {
		if a.Stop {
			continue
		}
		r := DrainRemaining{Instance: a.InstanceID, Box: a.Box, Workload: a.Workload}
		if len(a.Volumes) > 0 {
			r.Blocked = BlockedByVolumes
		} else {
			st.Done = false
		}
		st.Remaining = append(st.Remaining, r)
	}
	return st, nil
}

// FenceNode isolates a node suspected to have failed: its fencing token is
// invalidated (its reports are refused, the agent stops everything once it
// hears), and the instances and volumes it held are recorded; unfencing
// needs evidence that they were stopped and unmounted. Stateless instances
// are replaced on other nodes at once; instances with volumes are not, as
// a partitioned node may still be writing.
func (m *Master) FenceNode(name string, now time.Time, caller string) (cluster.Node, error) {
	as, err := m.NodeAssignments(name)
	if err != nil {
		return cluster.Node{}, err
	}
	var instances, volumes []string
	seen := map[string]bool{}
	for _, a := range as {
		if a.Stop && a.Status != nil && a.Status.Phase.Terminal() && a.Status.VolumesUnmounted {
			continue // confirmed gone before the fence
		}
		instances = append(instances, a.InstanceID)
		for _, v := range a.Volumes {
			if !seen[v] {
				seen[v] = true
				volumes = append(volumes, v)
			}
		}
	}
	sort.Strings(instances)
	sort.Strings(volumes)
	n, err := m.changeNode(func() (cluster.Node, error) { return m.Nodes.Fence(name, instances, volumes, now) })
	if err != nil {
		return n, err
	}
	if _, err := m.reconvergeNode(name, caller); err != nil {
		return n, err
	}
	return n, nil
}

// UnfenceNode clears the fence when ev covers every instance and volume
// recorded at fencing (cluster.ErrInsufficientEvidence otherwise). The node
// stays cordoned: uncordon it once it is known good.
func (m *Master) UnfenceNode(name string, ev cluster.StopEvidence, caller string) (cluster.Node, error) {
	n, err := m.changeNode(func() (cluster.Node, error) { return m.Nodes.Unfence(name, ev) })
	if err != nil {
		return n, err
	}
	// Proof may release stopping instances with volumes; let their Boxes
	// converge.
	_, err = m.reconvergeNode(name, caller)
	return n, err
}

// reconvergeNode starts a converge operation (the current revision again)
// for every Box with an assignment on the node. A Box with an operation in
// progress needs none: that operation converges it.
func (m *Master) reconvergeNode(name, caller string) ([]string, error) {
	as, err := m.NodeAssignments(name)
	if err != nil {
		return nil, err
	}
	boxes := map[string]bool{}
	for _, a := range as {
		if a.Box != "" && a.Job == "" {
			boxes[a.Box] = true
		}
	}
	names := make([]string, 0, len(boxes))
	for b := range boxes {
		names = append(names, b)
	}
	sort.Strings(names)
	var ops []string
	var errs []error
	for _, b := range names {
		rec, err := m.GetBox(b)
		if errors.Is(err, store.ErrNotFound) {
			continue // being deleted
		}
		if err != nil {
			errs = append(errs, err)
			continue
		}
		bundle := rec.Bundle
		res, err := m.ApplyBox(&bundle, "", caller)
		if errors.Is(err, operation.ErrTargetBusy) {
			m.notify(b)
			continue
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("box %s: %w", b, err))
			continue
		}
		ops = append(ops, res.Operation.ID)
	}
	return ops, errors.Join(errs...)
}

// evicting reports whether instances should leave the node: it is draining
// or fenced.
func evicting(n cluster.Node) bool { return n.Draining || n.Fenced }
