package master

import (
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/deploy"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/scheduler"
	"github.com/savana-id/kontiner/internal/store"
	"github.com/savana-id/kontiner/internal/volume"
)

// ErrVolumeExists means the volume is already requested on, or held by,
// another node.
var ErrVolumeExists = errors.New("volume already exists on another node")

// ErrInvalidVolume means the volume name is not allowed.
var ErrInvalidVolume = errors.New("invalid volume")

// VolumeRequest asks a worker to create a named volume. The worker creates
// it on its next sync and then reports it; the request is kept as the record
// of where the volume was meant to live.
type VolumeRequest struct {
	Name      string    `json:"name"`
	Node      string    `json:"node"`
	CreatedBy string    `json:"createdBy,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

func volumeRequestKey(name string) string { return "volumerequest/" + name }

// CreateVolume records that node must create volume name. Asking again for
// the same node returns the existing request; another node is refused.
func (m *Master) CreateVolume(name, node, caller string, now time.Time) (VolumeRequest, bool, error) {
	if err := volume.ValidateName(name); err != nil {
		return VolumeRequest{}, false, fmt.Errorf("%w: %v", ErrInvalidVolume, err)
	}
	if _, err := m.Nodes.Get(node); err != nil {
		return VolumeRequest{}, false, err
	}
	if it, err := m.KV.Get(volumeRequestKey(name)); err == nil {
		var req VolumeRequest
		if err := json.Unmarshal(it.Value, &req); err != nil {
			return VolumeRequest{}, false, err
		}
		if req.Node != node {
			return req, false, fmt.Errorf("%w: %q was created on node %s", ErrVolumeExists, name, req.Node)
		}
		return req, false, nil
	} else if !errors.Is(err, store.ErrNotFound) {
		return VolumeRequest{}, false, err
	}
	nodes, err := m.Nodes.List()
	if err != nil {
		return VolumeRequest{}, false, err
	}
	for _, n := range nodes {
		if n.Name != node && n.HasVolume(name) {
			return VolumeRequest{}, false, fmt.Errorf("%w: node %s already holds %q", ErrVolumeExists, n.Name, name)
		}
	}
	req := VolumeRequest{Name: name, Node: node, CreatedBy: caller, CreatedAt: now.UTC()}
	b, _ := json.Marshal(req)
	if _, err := m.KV.Put(volumeRequestKey(name), b, 0); err != nil {
		if errors.Is(err, store.ErrConflict) { // a concurrent request won
			return m.CreateVolume(name, node, caller, now)
		}
		return VolumeRequest{}, false, err
	}
	return req, true, nil
}

// volumeRequests returns every volume request by name.
func (m *Master) volumeRequests() (map[string]VolumeRequest, error) {
	items, err := m.KV.List("volumerequest/")
	if err != nil {
		return nil, err
	}
	out := map[string]VolumeRequest{}
	for k, it := range items {
		var req VolumeRequest
		if err := json.Unmarshal(it.Value, &req); err != nil {
			return nil, err
		}
		out[strings.TrimPrefix(k, "volumerequest/")] = req
	}
	return out, nil
}

// NodeVolumeRequests lists the volumes node must hold, sorted.
func (m *Master) NodeVolumeRequests(node string) ([]string, error) {
	reqs, err := m.volumeRequests()
	if err != nil {
		return nil, err
	}
	out := []string{}
	for name, r := range reqs {
		if r.Node == node {
			out = append(out, name)
		}
	}
	sort.Strings(out)
	return out, nil
}

// provisionVolumes creates the Box's volumes that req needs and that exist
// nowhere yet, on the node the workload would be placed on, so applying a
// Box is enough to deploy a stateful workload. It returns wait while a
// requested volume is not reported yet by its node (placement resumes once
// it is), or failure when no node could take the workload at all.
func (m *Master) provisionVolumes(rec BoxRecord, req scheduler.Request, nodes []cluster.Node, now time.Time) (wait, failure string, err error) {
	reqs, err := m.volumeRequests()
	if err != nil {
		return "", "", err
	}
	member := map[string]bool{}
	for _, v := range rec.Bundle.Volumes {
		member[v] = true
	}
	held := func(v string) bool {
		if _, moved := req.VolumeOwners[v]; moved {
			return true
		}
		for _, n := range nodes {
			if n.HasVolume(v) {
				return true
			}
		}
		return false
	}
	var missing, pending []string
	pinned := ""
	for _, v := range req.RequiredVolumes {
		switch r, requested := reqs[v]; {
		case held(v):
		case requested:
			if slices.ContainsFunc(nodes, func(n cluster.Node) bool { return n.Name == r.Node && n.SystemWorker != req.SystemOnly }) {
				return "", fmt.Sprintf("volume %q was requested on %s, which is ineligible for Box %s", v, r.Node, rec.Name), nil
			}
			pending = append(pending, fmt.Sprintf("%q on %s", v, r.Node))
			pinned = r.Node
		case member[v]:
			missing = append(missing, v)
		}
	}
	if len(missing) > 0 {
		node := pinned
		if node == "" {
			// Place as if the missing volumes were already there.
			sub := req
			sub.RequiredVolumes = nil
			for _, v := range req.RequiredVolumes {
				if !slices.Contains(missing, v) {
					sub.RequiredVolumes = append(sub.RequiredVolumes, v)
				}
			}
			res := scheduler.Schedule(sub, 1, nodes)
			if len(res.Placements) == 0 {
				if len(res.Unschedulable) == 0 {
					return "", unschedulable(1, nil), nil
				}
				return "", unschedulable(1, res.Unschedulable[0].Reasons), nil
			}
			node = res.Placements[0]
		}
		for _, v := range missing {
			if _, _, err := m.CreateVolume(v, node, "box/"+rec.Name, now); err != nil {
				return "", "", fmt.Errorf("provision volume %s: %w", v, err)
			}
			pending = append(pending, fmt.Sprintf("%q on %s", v, node))
		}
	}
	if len(pending) > 0 {
		return "waiting for volume " + strings.Join(pending, ", ") + " to be created", "", nil
	}
	return "", "", nil
}

// volumeMember is the status of a Box's Volume member: where it is, or
// that it is still being created. Volumes outlive the Box.
func (m *Master) volumeMember(name string, nodes []cluster.Node) (deploy.Member, error) {
	mem := deploy.Member{Kind: "Volume", Name: name, Phase: string(operation.Succeeded)}
	var on []string
	for _, n := range nodes {
		if n.HasVolume(name) {
			on = append(on, n.Name)
		}
	}
	if len(on) > 0 {
		mem.Reason = "on " + strings.Join(on, ", ") + "; kept when the Box is deleted"
		return mem, nil
	}
	reqs, err := m.volumeRequests()
	if err != nil {
		return mem, err
	}
	if r, ok := reqs[name]; ok {
		mem.Phase, mem.Reason = string(operation.Running), "being created on "+r.Node
		return mem, nil
	}
	mem.Reason = "created with the first instance that mounts it"
	return mem, nil
}
