package volume

import (
	"context"
	"errors"
	"fmt"

	"github.com/savana-id/kontiner/internal/operation"
)

// MoveTargets are the operation targets a move of volumes used by workload
// reserves together: the workload and every volume.
func MoveTargets(workload string, volumes []string) (target string, also []string) {
	for _, v := range volumes {
		also = append(also, "volume/"+v)
	}
	return "workload/" + workload, also
}

// RequestAbort asks a running move to stop; asking again is a no-op. Before the commit it is rolled
// back and ends Aborted; once committed the abort is refused.
func RequestAbort(ops *operation.Store, id string) (operation.Operation, error) {
	op, err := ops.Transition(id, []operation.Phase{operation.Pending, operation.Running}, operation.Aborting, "abort requested")
	if errors.Is(err, operation.ErrPhaseChanged) {
		if cur, gerr := ops.Get(id); gerr == nil && cur.Phase == operation.Aborting {
			return cur, nil // already requested
		}
	}
	if err != nil {
		return operation.Operation{}, fmt.Errorf("abort %s: %w", id, err)
	}
	return op, nil
}

// RunMove drives move operation id through Move: Running, then Succeeded,
// Aborted (abort before commit, source intact), or Failed. Progress records
// each step. The commit is the point of no return: once the ownership
// record is switched the operation can only succeed, and an abort that
// arrives later is refused by marking the result Succeeded.
func (m *Mover) RunMove(ctx context.Context, ops *operation.Store, id, name string, src, dst Store, fromNode, toNode string) (operation.Operation, error) {
	if _, err := ops.Transition(id, []operation.Phase{operation.Pending}, operation.Running, ""); err != nil {
		if op, gerr := ops.Get(id); gerr == nil && op.Phase == operation.Aborting {
			return ops.Transition(id, []operation.Phase{operation.Aborting}, operation.Aborted, "aborted before it started")
		}
		return operation.Operation{}, err
	}
	mv := *m
	mv.AbortRequested = func() bool {
		op, err := ops.Get(id)
		return err == nil && op.Phase == operation.Aborting
	}
	log := func(msg string) { _, _ = ops.RecordProgress(id, msg) }
	o, err := mv.Move(ctx, name, src, dst, fromNode, toNode, id, log)
	switch {
	case err == nil:
		return ops.Transition(id, []operation.Phase{operation.Running, operation.Aborting}, operation.Succeeded,
			fmt.Sprintf("%s owned by %s at generation %d", name, o.Owner, o.Generation))
	case errors.Is(err, ErrAborted):
		return ops.Transition(id, []operation.Phase{operation.Aborting}, operation.Aborted, "rolled back before commit; source unchanged")
	default:
		// A failure before the commit (or an unknown commit outcome) leaves
		// the source as the volume; ReconcileMoves removes the rest.
		return ops.Transition(id, []operation.Phase{operation.Running, operation.Aborting}, operation.Failed, err.Error())
	}
}
