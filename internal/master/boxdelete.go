package master

import (
	"encoding/json"
	"errors"
	"fmt"
	"strconv"
	"strings"

	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/store"
)

// OpDeleteBox is the operation type of a Box delete.
const OpDeleteBox = "delete-box"

// ErrDeleteNotAbortable means a Box delete cannot be aborted: its desired
// state is already gone, so stopping half-way would leave instances nobody
// manages. Re-apply the Box afterwards to bring it back.
var ErrDeleteNotAbortable = errors.New("master: a box delete cannot be aborted; apply the box again afterwards to restore it")

// deletion is the controller state of a Box delete.
type deletion struct {
	Box        string `json:"box"`
	HadIngress bool   `json:"hadIngress"`
	// WaitGen is the ingress generation without the Box's routes; instances
	// stop only once the ingress acknowledged it.
	WaitGen uint64 `json:"waitGen,omitempty"`
	// Kinds are the plugin kinds of the Box's objects: their watchers learn
	// the objects are gone.
	Kinds []string `json:"kinds,omitempty"`
}

func deletionKey(opID string) string { return "boxdelete/" + opID }

// DeleteBox starts deleting a Box: its desired state is removed at once
// (routes withdrawn, gone from the Box list), then the controller stops its
// instances, after the ingress dropped its routes. Volumes are kept, and so
// is the revision history: applying the Box again continues its revisions.
func (m *Master) DeleteBox(name, idempotencyKey, caller string) (operation.Operation, error) {
	return m.deleteBox(name, 0, idempotencyKey, caller)
}

// DeleteBoxAt is DeleteBox for a Box whose desired revision is still this one.
// Otherwise it is ErrStaleRevision and nothing is deleted. A Box that was
// deleted and applied again has other revisions.
func (m *Master) DeleteBoxAt(name string, revision int64, idempotencyKey, caller string) (operation.Operation, error) {
	if revision < 1 {
		return operation.Operation{}, fmt.Errorf("%w: a Box has no revision %d", ErrStaleRevision, revision)
	}
	return m.deleteBox(name, revision, idempotencyKey, caller)
}

// deleteBox deletes a Box, only at ifRevision unless that is 0.
func (m *Master) deleteBox(name string, ifRevision int64, idempotencyKey, caller string) (operation.Operation, error) {
	req := operation.Request{Type: OpDeleteBox, Target: boxTarget(name), IdempotencyKey: idempotencyKey, Fingerprint: deleteFingerprint(ifRevision), Caller: caller}
	rec, err := m.GetBox(name)
	if err != nil {
		// A retry after the delete finished finds its operation by key.
		if errors.Is(err, store.ErrNotFound) && idempotencyKey != "" {
			if op, oerr := m.Operations.CreateRequest(req); oerr == nil && op.Phase != operation.Pending {
				return op, staleDelete(op)
			} else if oerr == nil {
				_, _ = m.Operations.Advance(op.ID, operation.Failed, "box "+name+" not found")
			}
		}
		return operation.Operation{}, err
	}
	if ifRevision != 0 && rec.Revision != ifRevision {
		// Refuse without an operation, which would show as the Box's last one.
		// Only a retry has one already.
		if _, err := m.Operations.Requested(caller, idempotencyKey); idempotencyKey == "" || errors.Is(err, store.ErrNotFound) {
			return operation.Operation{}, staleRevision(rec, ifRevision)
		} else if err != nil {
			return operation.Operation{}, err
		}
	}
	op, err := m.Operations.CreateRequest(req)
	if err != nil {
		return operation.Operation{}, err
	}
	if op.Phase == operation.Pending {
		if err := m.beginDelete(op); err != nil && !errors.Is(err, operation.ErrPhaseChanged) {
			return op, err
		}
	}
	m.notify(name)
	if op, err = m.Operations.Get(op.ID); err != nil {
		return op, err
	}
	return op, staleDelete(op)
}

const deleteAt = "delete at "

// deleteFingerprint also keeps the condition with the operation, because the
// controller may begin the delete, at once or after a crash.
func deleteFingerprint(ifRevision int64) string {
	if ifRevision == 0 {
		return "delete"
	}
	return deleteAt + strconv.FormatInt(ifRevision, 10)
}

// deleteCondition is the only revision that op may delete, or 0.
func deleteCondition(op operation.Operation) (int64, error) {
	at, ok := strings.CutPrefix(op.Fingerprint, deleteAt)
	if !ok {
		return 0, nil
	}
	return strconv.ParseInt(at, 10, 64)
}

// staleDelete is ErrStaleRevision for a delete that ended because of it.
func staleDelete(op operation.Operation) error {
	if why, ok := strings.CutPrefix(op.Reason, ErrStaleRevision.Error()); ok && op.Phase == operation.Failed {
		return fmt.Errorf("%w%s", ErrStaleRevision, why)
	}
	return nil
}

// beginDelete removes the desired state and moves the operation to Running.
// It is safe to repeat after a crash at any point.
func (m *Master) beginDelete(op operation.Operation) error {
	box := op.Target[len("box/"):]
	if _, err := m.loadDeletion(op.ID); errors.Is(err, store.ErrNotFound) {
		rec, _, gerr := m.getBox(box)
		if errors.Is(gerr, store.ErrNotFound) {
			_, err := m.Operations.Transition(op.ID, []operation.Phase{operation.Pending}, operation.Failed, "box "+box+" not found")
			return err
		}
		if gerr != nil {
			return gerr
		}
		// The operation's target lock keeps this true until the Box is gone.
		if at, err := deleteCondition(op); err != nil {
			return err
		} else if at != 0 && rec.Revision != at {
			_, err := m.Operations.Transition(op.ID, []operation.Phase{operation.Pending}, operation.Failed, staleRevision(rec, at).Error())
			return err
		}
		raw, _ := json.Marshal(deletion{Box: box, HadIngress: len(rec.Bundle.Ingresses) > 0, Kinds: objectKinds(&rec.Bundle, nil)})
		if _, err := m.KV.Put(deletionKey(op.ID), raw, 0); err != nil && !errors.Is(err, store.ErrConflict) {
			return err
		}
	} else if err != nil {
		return err
	}
	if it, err := m.KV.Get(boxKey(box)); err == nil {
		m.sched.Lock() // see setDrainAt
		err := m.KV.Delete(boxKey(box), it.Revision)
		m.sched.Unlock()
		if err != nil && !errors.Is(err, store.ErrConflict) {
			return err
		}
	} else if !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err := m.KV.Delete(boxStateKey(box), -1); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err := m.releaseNodePorts(box, nil); err != nil {
		return err
	}
	if d, err := m.loadDeletion(op.ID); err != nil {
		return err
	} else if len(d.Kinds) > 0 {
		if err := m.dropObjectStatuses(box, d.Kinds); err != nil {
			return err
		}
		if err := m.objectsChanged(d.Kinds); err != nil {
			return err
		}
	}
	if _, err := m.Operations.RecordProgress(op.ID, "removed the desired state; routes withdrawn"); err != nil {
		return err
	}
	_, err := m.Operations.Transition(op.ID, []operation.Phase{operation.Pending}, operation.Running, "")
	return err
}

func (m *Master) loadDeletion(opID string) (deletion, error) {
	it, err := m.KV.Get(deletionKey(opID))
	if err != nil {
		return deletion{}, err
	}
	var d deletion
	err = json.Unmarshal(it.Value, &d)
	return d, err
}

// reconcileDelete advances a Box delete one step.
func (m *Master) reconcileDelete(op operation.Operation) error {
	if op.Phase == operation.Pending {
		return m.beginDelete(op)
	}
	d, err := m.loadDeletion(op.ID)
	if err != nil {
		return err
	}
	if d.HadIngress {
		if d.WaitGen == 0 {
			// The routes left the table when the desired state went;
			// remember the first generation without them.
			if err := m.refreshIngress(); err != nil {
				return err
			}
			c, _, err := m.ingressConfig()
			if err != nil {
				return err
			}
			d.WaitGen = max(c.Generation, 1)
			raw, _ := json.Marshal(d)
			if _, err := m.KV.Put(deletionKey(op.ID), raw, -1); err != nil {
				return err
			}
		}
		ack, _, err := m.ingressAck()
		if err != nil {
			return err
		}
		if ack < d.WaitGen {
			return m.progressOnce(op, fmt.Sprintf("waiting for the ingress to apply generation %d (routes removed)", d.WaitGen))
		}
	}
	all, revs, err := m.assignments()
	if err != nil {
		return err
	}
	left := 0
	for id, a := range all {
		if a.Box != d.Box {
			continue
		}
		left++
		if err := m.stop(a, revs[id]); err != nil && !errors.Is(err, store.ErrConflict) {
			return err
		}
	}
	if left > 0 {
		return m.progressOnce(op, fmt.Sprintf("stopping %d instance(s); volumes are released before they are forgotten", left))
	}
	// No instance is left to report one more.
	if err := m.forgetOOMs(d.Box); err != nil {
		return err
	}
	if _, err := m.Operations.Transition(op.ID, []operation.Phase{operation.Running}, operation.Succeeded,
		"box "+d.Box+" deleted; its volumes are kept"); err != nil {
		return err
	}
	return m.KV.Delete(deletionKey(op.ID), -1)
}

// progressOnce records msg unless it is already the latest progress entry.
func (m *Master) progressOnce(op operation.Operation, msg string) error {
	if n := len(op.Progress); n > 0 && op.Progress[n-1].Message == msg {
		return nil
	}
	_, err := m.Operations.RecordProgress(op.ID, msg)
	return err
}
