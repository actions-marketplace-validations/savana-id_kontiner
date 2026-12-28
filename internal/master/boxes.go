package master

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"strconv"
	"strings"
	"time"

	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/store"
)

// BoxRecord is a Box's desired state: its current revision and bundle.
type BoxRecord struct {
	Name      string          `json:"name"`
	Revision  int64           `json:"revision"`
	Digest    string          `json:"digest"` // sha256 of the canonical bundle
	Bundle    manifest.Bundle `json:"bundle"`
	UpdatedAt time.Time       `json:"updatedAt"`
	// DeclaredReplicas is, per workload, the replicas of the manifest last
	// applied (not of a patch): a horizontally scaled workload keeps its
	// scaled count while this stays the same.
	DeclaredReplicas map[string]int `json:"declaredReplicas,omitempty"`
	// Operation, Action, and RolledBackTo say which operation recorded this
	// revision and how it was made (BoxRevisions). Revisions of an older
	// master do not have them.
	Operation    string `json:"operation,omitempty"`
	Action       string `json:"action,omitempty"`
	RolledBackTo int64  `json:"rolledBackTo,omitempty"`
}

// OpApplyBox is the operation type of a Box apply.
const OpApplyBox = "apply-box"

func boxKey(name string) string               { return "boxes/" + name }
func boxRevKey(name string, rev int64) string { return fmt.Sprintf("boxrev/%s/%012d", name, rev) }
func boxTarget(name string) string            { return "box/" + name }

func digest(b *manifest.Bundle) (string, []byte, error) {
	raw, err := json.Marshal(b)
	if err != nil {
		return "", nil, err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:]), raw, nil
}

// GetBox returns a Box's desired state.
func (m *Master) GetBox(name string) (BoxRecord, error) {
	rec, _, err := m.getBox(name)
	return rec, err
}

func (m *Master) getBox(name string) (BoxRecord, int64, error) {
	it, err := m.KV.Get(boxKey(name))
	if err != nil {
		return BoxRecord{}, 0, err
	}
	var rec BoxRecord
	if err := json.Unmarshal(it.Value, &rec); err != nil {
		return BoxRecord{}, 0, err
	}
	return rec, it.Revision, nil
}

// ApplyResult is what an apply returns.
type ApplyResult struct {
	Operation operation.Operation
	Box       BoxRecord
	Changed   bool // a new revision was recorded
}

// ApplyBox records the bundle as the Box's desired state and starts an
// apply-box operation for the controller to roll out. caller is the
// authenticated identity.
//
// The operation is created first, so its target lock serializes applies to
// the same Box. An idempotency key is bound to the bundle digest and the
// caller: the same request returns the original operation, a different one
// with the same key is refused. A bundle identical to the current revision
// records no new revision; the operation still runs so the controller
// converges the Box to it.
//
// Crash safety (no multi-key transactions): history is written first
// (create-only), then the Box record (CAS), then the operation is bound to the
// revision. A crash after any step leaves the operation unbound; a retry with
// the same key finishes the recording, and the controller fails an unbound
// operation after UnboundGrace. An orphan history entry is never reused: the
// next revision number is above every recorded one.
//
// A workload in scaling mode horizontal keeps the replica count of the
// current revision (bounded by the new min/max) when it was already
// horizontal there: the autoscaler owns that count, so applying the
// manifest again does not undo its last decision.
func (m *Master) ApplyBox(b *manifest.Bundle, idempotencyKey, caller string) (ApplyResult, error) {
	return m.applyBox(b, idempotencyKey, caller, true, origin{action: ActionApply})
}

// applyBox is ApplyBox; keepScaled false records b's replica counts as
// given (PatchWorkload: the patch says what it changes).
func (m *Master) applyBox(b *manifest.Bundle, idempotencyKey, caller string, keepScaled bool, from origin) (ApplyResult, error) {
	// Every apply (a manifest, a patch, a restart, a rollback, a repair)
	// takes the Configs' current contents and Secrets' fingerprints.
	b, err := m.resolveRefs(b, nil)
	if err != nil {
		return ApplyResult{}, err
	}
	if err := m.CheckObjects(b); err != nil {
		return ApplyResult{}, err
	}
	sum, _, err := digest(b)
	if err != nil {
		return ApplyResult{}, err
	}
	op, err := m.Operations.CreateRequest(operation.Request{Type: OpApplyBox, Target: boxTarget(b.Box),
		IdempotencyKey: idempotencyKey, Fingerprint: sum, Caller: caller})
	if err != nil {
		return ApplyResult{}, err
	}
	if op.Ref != "" || op.Phase != operation.Pending {
		// Replay of a request that already recorded its revision.
		rec, err := m.BoundRevision(op)
		return ApplyResult{Operation: op, Box: rec}, err
	}
	for attempt := 0; ; attempt++ {
		res, err := m.recordApply(op, b, sum, keepScaled, from)
		if errors.Is(err, store.ErrConflict) && attempt < 3 {
			continue // a concurrent retry of this same request moved first
		}
		if err != nil {
			return m.failApply(op, err)
		}
		m.notify(b.Box)
		return res, nil
	}
}

// sum, the digest of b as requested, fingerprints the operation; the
// revision records the digest of what is stored.
func (m *Master) recordApply(op operation.Operation, b *manifest.Bundle, sum string, keepScaled bool, from origin) (ApplyResult, error) {
	rec, rev, err := m.getBox(b.Box)
	switch {
	case errors.Is(err, store.ErrNotFound):
		rec, rev = BoxRecord{Name: b.Box}, 0
	case err != nil:
		return ApplyResult{}, err
	}
	// The operation's target lock and the CAS on rev keep this true until the
	// new revision is recorded. When this operation recorded rec itself, a
	// concurrent retry of the same request was faster.
	if from.ifRevision != 0 && rec.Revision != from.ifRevision && rec.Operation != op.ID {
		return ApplyResult{}, staleRevision(rec, from.ifRevision)
	}
	declared := rec.DeclaredReplicas
	if keepScaled {
		declared = declaredReplicas(b.WithoutAgents())
		if kept := keepScaledReplicas(rec, b); kept != nil {
			b = kept
		}
		if kept := keepRestarts(rec, b); kept != nil {
			b = kept
		}
	}
	// The agents of the plugins whose kinds the Box uses, as registered now.
	if b, err = m.withAgents(b); err != nil {
		return ApplyResult{}, err
	}
	if sum, _, err = digest(b); err != nil {
		return ApplyResult{}, err
	}
	// A new declared count is recorded too, so the next apply compares
	// with it.
	changed := rec.Digest != sum || !maps.Equal(rec.DeclaredReplicas, declared)
	msg := fmt.Sprintf("no changes; converging to revision %d", rec.Revision)
	if changed {
		top, err := m.highestRevision(b.Box)
		if err != nil {
			return ApplyResult{}, err
		}
		old := rec.Bundle
		rec.Revision = max(rec.Revision, top) + 1
		rec.Digest, rec.Bundle, rec.UpdatedAt, rec.DeclaredReplicas = sum, *b, time.Now().UTC(), declared
		rec.Operation, rec.Action, rec.RolledBackTo = op.ID, from.action, from.from
		if err := m.recordRevision(rec, rev); err != nil {
			return ApplyResult{}, err
		}
		msg = fmt.Sprintf("recorded revision %d", rec.Revision)
		// The revision is recorded: a failure here only delays watchers
		// until their next deadline, when they get the full list anyway.
		_ = m.dropRemovedStatuses(rec.Name, &old, b)
		_ = m.objectsChanged(objectKinds(&old, b))
	}
	if op, err = m.Operations.SetRef(op.ID, revRef(rec.Name, rec.Revision)); err != nil {
		return ApplyResult{}, err
	}
	if op, err = m.Operations.RecordProgress(op.ID, msg); err != nil {
		return ApplyResult{}, err
	}
	return ApplyResult{Operation: op, Box: rec, Changed: changed}, nil
}

func revRef(box string, rev int64) string { return fmt.Sprintf("%s@%d", box, rev) }

// ErrUnbound means an apply operation was never bound to a revision.
var ErrUnbound = errors.New("master: operation is not bound to a revision")

// BoundRevision returns the Box revision an apply operation rolls out (from
// history, so a later apply does not change the answer).
func (m *Master) BoundRevision(op operation.Operation) (BoxRecord, error) {
	at := strings.LastIndex(op.Ref, "@")
	if op.Ref == "" || at < 0 {
		return BoxRecord{}, ErrUnbound
	}
	n, err := strconv.ParseInt(op.Ref[at+1:], 10, 64)
	if err != nil {
		return BoxRecord{}, err
	}
	it, err := m.KV.Get(boxRevKey(op.Ref[:at], n))
	if err != nil {
		return BoxRecord{}, err
	}
	var rec BoxRecord
	err = json.Unmarshal(it.Value, &rec)
	return rec, err
}

func (m *Master) highestRevision(box string) (int64, error) {
	items, err := m.KV.List(fmt.Sprintf("boxrev/%s/", box))
	if err != nil {
		return 0, err
	}
	var top int64
	for k := range items {
		n, err := strconv.ParseInt(k[strings.LastIndex(k, "/")+1:], 10, 64)
		if err == nil && n > top {
			top = n
		}
	}
	return top, nil
}

// recordRevision writes the revision to history (create-only, never
// overwritten) and then makes it current with a CAS on the Box record.
func (m *Master) recordRevision(rec BoxRecord, expectedRev int64) error {
	raw, err := json.Marshal(rec)
	if err != nil {
		return err
	}
	if _, err := m.KV.Put(boxRevKey(rec.Name, rec.Revision), raw, 0); err != nil {
		return err
	}
	_, err = m.KV.Put(boxKey(rec.Name), raw, expectedRev)
	return err
}

func (m *Master) failApply(op operation.Operation, cause error) (ApplyResult, error) {
	if _, err := m.Operations.Advance(op.ID, operation.Failed, "record desired state: "+cause.Error()); err != nil {
		return ApplyResult{}, errors.Join(cause, err)
	}
	return ApplyResult{}, cause
}

// ErrNotAbortable means the operation is already finished.
var ErrNotAbortable = errors.New("master: operation already finished")

// AbortOperation stops an operation. A Pending operation has started no work
// and becomes Aborted at once, releasing its target. A Running one moves to
// Aborting; its controller finishes the abort.
func (m *Master) AbortOperation(id, reason string) (operation.Operation, error) {
	for {
		op, err := m.Operations.Get(id)
		if err != nil {
			return operation.Operation{}, err
		}
		if op.Type == OpDeleteBox && !op.Phase.Terminal() {
			return operation.Operation{}, ErrDeleteNotAbortable
		}
		var next operation.Phase
		switch op.Phase {
		case operation.Pending:
			next = operation.Aborted
		case operation.Running:
			next = operation.Aborting
		case operation.Aborting:
			return op, nil
		default:
			return operation.Operation{}, ErrNotAbortable
		}
		op, err = m.Operations.Transition(id, []operation.Phase{op.Phase}, next, reason)
		if errors.Is(err, operation.ErrPhaseChanged) {
			continue // the controller moved it first: decide again
		}
		if err == nil {
			m.notify(strings.TrimPrefix(op.Target, "box/"))
		}
		return op, err
	}
}
