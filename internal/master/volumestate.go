package master

import "github.com/savana-id/kontiner/internal/volume"

// MoveOperation is the operation type of a volume move.
const MoveOperation = "volume-move"

// VolumeState answers a worker reconciling moves: the ownership record of
// each named volume that has one, and the IDs of move operations still
// running (their leftovers must not be touched). Callers validate names.
func (m *Master) VolumeState(names []string) (map[string]volume.Ownership, []string, error) {
	owners := map[string]volume.Ownership{}
	for _, n := range names {
		o, ok, err := volume.LoadOwnership(m.KV, n)
		if err != nil {
			return nil, nil, err
		}
		if ok {
			owners[n] = o
		}
	}
	ops, err := m.Operations.List()
	if err != nil {
		return nil, nil, err
	}
	running := []string{}
	for _, op := range ops {
		if op.Type == MoveOperation && !op.Phase.Terminal() {
			running = append(running, op.ID)
		}
	}
	open, err := m.openMigrations()
	if err != nil {
		return nil, nil, err
	}
	for _, mg := range open {
		// After an undo the source has its volumes back, and the target may
		// delete its copies.
		if mg.Stage != StageRestart {
			running = append(running, mg.Operation)
		}
	}
	return owners, running, nil
}
