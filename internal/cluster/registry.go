package cluster

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/savana-id/kontiner/internal/store"
)

const nodePrefix = "nodes/"

// NodeRegistry stores worker node records in a KV store. The controller lists
// it for `kontiner get nodes` and the scheduler reads it for placement.
type NodeRegistry struct {
	kv store.KV
}

// NewNodeRegistry returns a registry backed by kv.
func NewNodeRegistry(kv store.KV) *NodeRegistry {
	return &NodeRegistry{kv: kv}
}

func nodeKey(name string) string { return nodePrefix + name }

// Register adds a new node. Registration is create-only: registering a name
// that already exists returns an error, so a replayed enrollment cannot
// overwrite a live node.
func (r *NodeRegistry) Register(n Node) error {
	if n.Name == "" {
		return errors.New("register: empty node name")
	}
	b, err := json.Marshal(n)
	if err != nil {
		return err
	}
	if _, err := r.kv.Put(nodeKey(n.Name), b, 0); err != nil {
		if errors.Is(err, store.ErrConflict) {
			return fmt.Errorf("node %q already registered", n.Name)
		}
		return err
	}
	return nil
}

// Get returns a node by name.
func (r *NodeRegistry) Get(name string) (Node, error) {
	it, err := r.kv.Get(nodeKey(name))
	if err != nil {
		return Node{}, err
	}
	var n Node
	if err := json.Unmarshal(it.Value, &n); err != nil {
		return Node{}, err
	}
	return n, nil
}

// update applies fn to a node and persists it with compare-and-swap, retrying
// on a concurrent modification.
func (r *NodeRegistry) update(name string, fn func(*Node) error) (Node, error) {
	for {
		it, err := r.kv.Get(nodeKey(name))
		if err != nil {
			return Node{}, err
		}
		var n Node
		if err := json.Unmarshal(it.Value, &n); err != nil {
			return Node{}, err
		}
		if err := fn(&n); err != nil {
			return Node{}, err
		}
		b, err := json.Marshal(n)
		if err != nil {
			return Node{}, err
		}
		if _, err := r.kv.Put(nodeKey(name), b, it.Revision); err != nil {
			if errors.Is(err, store.ErrConflict) {
				continue
			}
			return Node{}, err
		}
		return n, nil
	}
}

// Cordon marks a node unschedulable without evicting its instances.
func (r *NodeRegistry) Cordon(name string) (Node, error) {
	return r.update(name, func(n *Node) error { n.Cordoned = true; return nil })
}

// Uncordon makes a node schedulable again.
func (r *NodeRegistry) Uncordon(name string) (Node, error) {
	return r.update(name, func(n *Node) error { n.Cordoned = false; return nil })
}

// SetDrain marks a node draining (also unschedulable). The controller evicts
// its instances; this only records intent.
func (r *NodeRegistry) SetDrain(name string, draining bool) (Node, error) {
	return r.update(name, func(n *Node) error { n.Draining = draining; return nil })
}

// Heartbeat records that the node was seen at t.
func (r *NodeRegistry) Heartbeat(name string, t time.Time) (Node, error) {
	return r.update(name, func(n *Node) error { n.LastHeartbeat = t.UTC(); return nil })
}

// Fence isolates a suspected-failed node: it bumps the fence epoch (invalidating
// the node's token) and marks it fenced and unschedulable, and records the
// instances and volumes that must be proven stopped before any takeover. It is
// idempotent per epoch: a node already fenced is returned unchanged.
//
// Note: bumping the epoch rejects the old node's future API calls, but it does
// not by itself stop a writer already running during a network partition — that
// is why takeover requires StopEvidence at Unfence time.
func (r *NodeRegistry) Fence(name string, instances, volumes []string, at time.Time) (Node, error) {
	return r.update(name, func(n *Node) error {
		if n.Fenced {
			return nil
		}
		n.Fenced = true
		n.FenceEpoch++
		n.Cordoned = true
		n.FenceInfo = &FenceInfo{
			Epoch:     n.FenceEpoch,
			Instances: instances,
			Volumes:   volumes,
			At:        at.UTC(),
		}
		return nil
	})
}

// Unfence clears the fenced state only when ev proves every fenced instance was
// stopped and every fenced volume unmounted; otherwise it returns
// ErrInsufficientEvidence. The bumped epoch is kept (so any still-partitioned
// old process stays rejected) and the node stays cordoned until reconciliation
// explicitly uncordons it.
func (r *NodeRegistry) Unfence(name string, ev StopEvidence) (Node, error) {
	return r.update(name, func(n *Node) error {
		if !n.Fenced {
			return nil
		}
		fi := FenceInfo{}
		if n.FenceInfo != nil {
			fi = *n.FenceInfo
		}
		if !ev.Satisfies(fi) {
			return ErrInsufficientEvidence
		}
		n.Fenced = false
		n.FenceInfo = nil
		// Cordon is intentionally left set; reconciliation uncordons.
		return nil
	})
}

// List returns all registered nodes sorted by name.
func (r *NodeRegistry) List() ([]Node, error) {
	items, err := r.kv.List(nodePrefix)
	if err != nil {
		return nil, err
	}
	out := make([]Node, 0, len(items))
	for _, it := range items {
		var n Node
		if err := json.Unmarshal(it.Value, &n); err != nil {
			return nil, err
		}
		out = append(out, n)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}
