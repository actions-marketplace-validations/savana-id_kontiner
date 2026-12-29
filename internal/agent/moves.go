package agent

import (
	"context"
	"fmt"
	"slices"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/volume"
)

// VolumeStateAPI is the part of the master API move cleanup needs.
type VolumeStateAPI interface {
	VolumeState(ctx context.Context, r api.VolumeStateRequest) (api.VolumeState, error)
}

// MoveCleanup finishes or rolls back interrupted volume moves on this node
// (volume.Store.ReconcileMoves), using the master's ownership records.
type MoveCleanup struct {
	Store *volume.Store
	Snap  volume.Snapshotter
	Node  string
}

// cleanupMoves runs one reconcile pass. It returns the findings that need
// an operator (conflicts, stale copies still in use) as problems.
func (s *Syncer) cleanupMoves(ctx context.Context) []string {
	mc := s.Moves
	api, ok := s.API.(VolumeStateAPI)
	if mc == nil || !ok {
		return nil
	}
	names, err := mc.Store.Names()
	if err != nil {
		return []string{"volume cleanup: " + err.Error()}
	}
	if len(names) == 0 {
		return nil
	}
	vs, err := api.VolumeState(ctx, apiVolumeStateRequest(s.cpEpoch, names))
	if err != nil {
		// Without a current answer nothing is deleted.
		return []string{"volume cleanup: " + err.Error()}
	}
	lookup := func(name string) (volume.Ownership, bool, error) {
		if !slices.Contains(names, name) {
			return volume.Ownership{}, false, fmt.Errorf("volume %s appeared during cleanup; next round", name)
		}
		o, ok := vs.Owners[name]
		return o, ok, nil
	}
	running := func(op string) bool { return slices.Contains(vs.RunningMoves, op) || s.Mover.busy(op) }
	got, err := mc.Store.ReconcileMoves(ctx, mc.Node, lookup, mc.Snap, running)
	var problems []string
	for _, c := range got {
		if c.Moving {
			continue
		}
		if c.Done {
			if s.Log != nil {
				fmt.Fprintf(s.Log, "worker: volume %s: %s\n", c.Volume, c.Action)
			}
		} else {
			problems = append(problems, fmt.Sprintf("volume %s: %s", c.Volume, c.Action))
		}
	}
	if err != nil {
		problems = append(problems, "volume cleanup: "+err.Error())
	}
	return problems
}

func apiVolumeStateRequest(cp int64, names []string) api.VolumeStateRequest {
	return api.VolumeStateRequest{ControlPlaneEpoch: cp, Names: names}
}
