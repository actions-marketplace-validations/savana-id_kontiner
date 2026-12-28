// Package operation models the control plane's asynchronous operations:
// create/apply/move and the like. Operations are idempotent by key, enforce at
// most one in-flight operation per target (workload or volume), and record
// timestamped progress as they advance through phases. State lives in a KV
// store so progress survives a controller restart.
package operation

import (
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"time"

	"github.com/savana-id/kontiner/internal/store"
)

// ErrTargetBusy means the target already has an operation in progress.
var ErrTargetBusy = errors.New("operation: target has an operation in progress")

// ErrIdempotencyMismatch means an idempotency key was reused for a request that
// differs from the one that first created it (different type or target). The
// caller must use a fresh key for a genuinely different request.
var ErrIdempotencyMismatch = errors.New("operation: idempotency key reused with a different request")

// Request describes a new operation. Fingerprint identifies the payload
// (e.g. a bundle digest) and Caller the authenticated identity: a retry with
// the same idempotency key must match all of them, and keys are scoped per
// caller so one caller can never replay another's operation.
type Request struct {
	Type, Target   string
	IdempotencyKey string
	Fingerprint    string
	Caller         string
	// Also lists further targets the operation reserves with Target, e.g.
	// the volumes of a move: all are held, or the request is ErrTargetBusy.
	Also []string
}

// sameRequest reports whether op was created by the same logical request.
func sameRequest(op Operation, r Request) bool {
	return op.Type == r.Type && op.Target == r.Target && op.Fingerprint == r.Fingerprint && op.Caller == r.Caller &&
		slices.Equal(op.Also, extraTargets(r.Target, r.Also))
}

// extraTargets is Also sorted, without duplicates or the primary target.
func extraTargets(primary string, also []string) []string {
	var out []string
	for _, t := range also {
		if t != primary && t != "" && !slices.Contains(out, t) {
			out = append(out, t)
		}
	}
	slices.Sort(out)
	return out
}

// Phase is an operation's lifecycle phase.
type Phase string

const (
	Pending   Phase = "Pending"
	Running   Phase = "Running"
	Succeeded Phase = "Succeeded"
	Failed    Phase = "Failed"
	// Aborting marks an operation rolling back its partial effects (e.g. a move
	// aborted before commit); Aborted is the terminal state once rollback and
	// cleanup have been verified.
	Aborting Phase = "Aborting"
	Aborted  Phase = "Aborted"
)

// Terminal reports whether the phase is an end state. Aborting is not terminal:
// the rollback is still in progress and the target lock is still held.
func (p Phase) Terminal() bool { return p == Succeeded || p == Failed || p == Aborted }

// Progress is one timestamped step in an operation's history.
type Progress struct {
	Time    time.Time `json:"time"`
	Message string    `json:"message"`
}

// Operation is an asynchronous unit of work.
type Operation struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	Target string `json:"target"`
	// Also are further targets reserved with Target (see Request.Also).
	Also           []string `json:"also,omitempty"`
	IdempotencyKey string   `json:"idempotencyKey,omitempty"`
	Fingerprint    string   `json:"fingerprint,omitempty"`
	Caller         string   `json:"caller,omitempty"`
	// Ref binds the operation to what it acts on, e.g. the Box revision it
	// rolls out. Set once with SetRef.
	Ref       string     `json:"ref,omitempty"`
	Phase     Phase      `json:"phase"`
	Reason    string     `json:"reason,omitempty"`
	Progress  []Progress `json:"progress,omitempty"`
	CreatedAt time.Time  `json:"createdAt"`
	UpdatedAt time.Time  `json:"updatedAt"`
}

// Store persists operations in a KV store.
type Store struct {
	kv    store.KV
	now   func() time.Time
	newID func() string
}

// NewStore returns an operation store backed by kv.
func NewStore(kv store.KV) *Store {
	return &Store{kv: kv, now: time.Now, newID: randID}
}

func opKey(id string) string      { return "operations/" + id }
func idemKey(key string) string   { return "idempotency/" + key }
func activeKey(tgt string) string { return "active/" + tgt }

// Create starts a new operation of opType against target.
//
// Idempotency key: when non-empty, a repeat call with the same key returns the
// original operation (before and after it completes) rather than starting a new
// one, provided the request matches; reusing a key for a different type or
// target returns ErrIdempotencyMismatch. The key is a cluster-wide string
// chosen by the caller (scope it per resource, e.g. "apply:workload/notes:v3").
// Its index is retained for the operation's lifetime and beyond so late retries
// stay idempotent; garbage-collecting old keys is deferred and must never
// reclaim a key whose operation is still active.
//
// If a different operation is already in progress against target, it returns
// ErrTargetBusy. The target lock is released only by the owning operation, when
// it reaches a terminal phase (its effects are then settled).
func (s *Store) Create(opType, target, idempotencyKey string) (Operation, error) {
	return s.CreateRequest(Request{Type: opType, Target: target, IdempotencyKey: idempotencyKey})
}

// Requested returns the operation that caller started with this idempotency
// key, or store.ErrNotFound.
func (s *Store) Requested(caller, idempotencyKey string) (Operation, error) {
	return s.byIdempotency(caller + "\x00" + idempotencyKey)
}

// CreateRequest is Create with a payload fingerprint and caller identity.
func (s *Store) CreateRequest(r Request) (Operation, error) {
	opType, target := r.Type, r.Target
	idempotencyKey := ""
	if r.IdempotencyKey != "" {
		idempotencyKey = r.Caller + "\x00" + r.IdempotencyKey
	}
	if idempotencyKey != "" {
		if op, err := s.byIdempotency(idempotencyKey); err == nil {
			if !sameRequest(op, r) {
				return Operation{}, ErrIdempotencyMismatch
			}
			return op, nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return Operation{}, err
		}
	}

	waits := 0
	for {
		id := s.newID()
		// Write the op record BEFORE taking the target lock, so the lock never
		// points at an op that does not exist yet. If we fail to win the lock,
		// we delete this orphan record below.
		now := s.now().UTC()
		op := Operation{
			ID:             id,
			Type:           opType,
			Target:         target,
			Also:           extraTargets(target, r.Also),
			IdempotencyKey: r.IdempotencyKey,
			Fingerprint:    r.Fingerprint,
			Caller:         r.Caller,
			Phase:          Pending,
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		if _, err := s.put(op, 0); err != nil {
			return Operation{}, err
		}

		_, err := s.kv.Put(activeKey(target), []byte(id), 0) // create-only lock
		if err == nil {
			if berr := s.lockAlso(op); berr != nil {
				s.discard(id)
				_ = s.releaseActive(target, id)
				return Operation{}, berr
			}
			if idempotencyKey != "" {
				if _, ierr := s.kv.Put(idemKey(idempotencyKey), []byte(id), 0); ierr != nil {
					if errors.Is(ierr, store.ErrConflict) {
						// Another op already claimed this key: abandon ours.
						s.discard(id)
						s.releaseAll(op)
						if existing, berr := s.byIdempotency(idempotencyKey); berr == nil {
							if !sameRequest(existing, r) {
								return Operation{}, ErrIdempotencyMismatch
							}
							return existing, nil
						}
					}
					return Operation{}, ierr
				}
			}
			return op, nil
		}
		if !errors.Is(err, store.ErrConflict) {
			s.discard(id)
			return Operation{}, err
		}

		// Lost the lock. Inspect the holder before discarding our orphan record.
		it, gerr := s.kv.Get(activeKey(target))
		if gerr != nil {
			s.discard(id)
			if errors.Is(gerr, store.ErrNotFound) {
				continue // lock vanished, retry
			}
			return Operation{}, gerr
		}
		holder, _, herr := s.get(string(it.Value))
		if herr != nil {
			// Dangling lock pointing at a missing op: clear it and retry.
			s.discard(id)
			_ = s.kv.Delete(activeKey(target), it.Revision)
			continue
		}
		if idempotencyKey != "" && holder.IdempotencyKey == r.IdempotencyKey && holder.Caller == r.Caller {
			s.discard(id)
			// The holder is the same logical operation only once the key
			// index names it: until then it can still lose the key to a
			// request for another target and discard itself, and its ID
			// must not be handed out. Wait for the claim.
			existing, ierr := s.byIdempotency(idempotencyKey)
			if ierr == nil {
				if !sameRequest(existing, r) {
					return Operation{}, ErrIdempotencyMismatch
				}
				return existing, nil
			}
			if !errors.Is(ierr, store.ErrNotFound) {
				return Operation{}, ierr
			}
			if waits++; waits > maxClaimWaits {
				// The holder never claimed its key (its creator died
				// mid-way): the target stays busy until it is resolved.
				return Operation{}, ErrTargetBusy
			}
			time.Sleep(claimWait)
			continue
		}
		if holder.Phase.Terminal() {
			// Stale lock from a finished op: release and retry.
			s.discard(id)
			if derr := s.kv.Delete(activeKey(target), it.Revision); derr != nil && !errors.Is(derr, store.ErrConflict) {
				return Operation{}, derr
			}
			continue
		}
		s.discard(id)
		return Operation{}, ErrTargetBusy
	}
}

// discard best-effort removes an orphan op record created while racing for a
// target lock that another operation won.
// A retry that finds its original holding the target lock waits up to
// maxClaimWaits*claimWait for the original to claim the idempotency key.
var (
	claimWait     = 10 * time.Millisecond
	maxClaimWaits = 200
)

func (s *Store) discard(id string) { _ = s.kv.Delete(opKey(id), -1) }

func (s *Store) byIdempotency(key string) (Operation, error) {
	it, err := s.kv.Get(idemKey(key))
	if err != nil {
		return Operation{}, err
	}
	op, _, err := s.get(string(it.Value))
	return op, err
}

// Get returns an operation by ID.
func (s *Store) Get(id string) (Operation, error) {
	op, _, err := s.get(id)
	return op, err
}

// ErrRefBound means the operation is already bound to a different ref.
var ErrRefBound = errors.New("operation: already bound to a different ref")

// SetRef binds the operation to ref. Binding the same ref again is a no-op.
func (s *Store) SetRef(id, ref string) (Operation, error) {
	return s.update(id, func(op *Operation) error {
		if op.Ref != "" && op.Ref != ref {
			return fmt.Errorf("%w: %s has %s", ErrRefBound, op.ID, op.Ref)
		}
		op.Ref = ref
		return nil
	})
}

// RecordProgress appends a timestamped progress message.
func (s *Store) RecordProgress(id, message string) (Operation, error) {
	return s.update(id, func(op *Operation) error {
		op.Progress = append(op.Progress, Progress{Time: s.now().UTC(), Message: message})
		return nil
	})
}

// Advance moves the operation to phase with an optional reason, recording the
// transition in the progress log first. On a terminal phase it releases the
// target lock so new operations can run.
func (s *Store) Advance(id string, phase Phase, reason string) (Operation, error) {
	return s.Transition(id, nil, phase, reason)
}

// ErrPhaseChanged means the operation was no longer in an expected phase: a
// concurrent writer (the controller, an abort) moved it first.
var ErrPhaseChanged = errors.New("operation: phase changed concurrently")

// Transition is Advance guarded by the current phase: it applies only if the
// operation is in one of from (any phase when from is empty), checked and
// written in one compare-and-swap. A finished operation never moves.
func (s *Store) Transition(id string, from []Phase, phase Phase, reason string) (Operation, error) {
	op, err := s.update(id, func(op *Operation) error {
		if op.Phase.Terminal() {
			return fmt.Errorf("%w: %s is already %s", ErrPhaseChanged, op.ID, op.Phase)
		}
		if len(from) > 0 && !slices.Contains(from, op.Phase) {
			return fmt.Errorf("%w: %s is %s", ErrPhaseChanged, op.ID, op.Phase)
		}
		op.Progress = append(op.Progress, Progress{Time: s.now().UTC(), Message: "phase -> " + string(phase)})
		op.Phase = phase
		op.Reason = reason
		return nil
	})
	if err != nil {
		return Operation{}, err
	}
	if phase.Terminal() {
		for _, t := range append([]string{op.Target}, op.Also...) {
			if err := s.releaseActive(t, op.ID); err != nil {
				return Operation{}, err
			}
		}
	}
	return op, nil
}

// lockAlso takes op's further target locks in order. A lock left by a
// finished or vanished operation is cleared; one held by a running
// operation releases those taken so far and fails with ErrTargetBusy.
func (s *Store) lockAlso(op Operation) error {
	for i := 0; i < len(op.Also); i++ {
		t := op.Also[i]
		_, err := s.kv.Put(activeKey(t), []byte(op.ID), 0)
		if err == nil {
			continue
		}
		if errors.Is(err, store.ErrConflict) {
			if it, gerr := s.kv.Get(activeKey(t)); gerr == nil {
				if h, _, herr := s.get(string(it.Value)); herr != nil || h.Phase.Terminal() {
					if derr := s.kv.Delete(activeKey(t), it.Revision); derr == nil || errors.Is(derr, store.ErrConflict) {
						i-- // stale: retry this target
						continue
					}
				}
			} else if errors.Is(gerr, store.ErrNotFound) {
				i--
				continue
			}
			err = ErrTargetBusy
		}
		for _, held := range op.Also[:i] {
			_ = s.releaseActive(held, op.ID)
		}
		return err
	}
	return nil
}

func (s *Store) releaseAll(op Operation) {
	for _, t := range append([]string{op.Target}, op.Also...) {
		_ = s.releaseActive(t, op.ID)
	}
}

// RecoverIncomplete fails Pending operations older than grace that do not
// hold every lock they reserve: their creator died between locks, so they
// never started. Failing them releases the locks they did take. Run it from
// the controller before admitting work.
func (s *Store) RecoverIncomplete(grace time.Duration) ([]Operation, error) {
	ops, err := s.List()
	if err != nil {
		return nil, err
	}
	var out []Operation
	var errs []error
	for _, op := range ops {
		if op.Phase != Pending || s.now().Sub(op.CreatedAt) < grace {
			continue
		}
		complete := true
		for _, t := range append([]string{op.Target}, op.Also...) {
			it, err := s.kv.Get(activeKey(t))
			if err != nil || string(it.Value) != op.ID {
				complete = false
				break
			}
		}
		if complete {
			continue
		}
		f, err := s.Transition(op.ID, []Phase{Pending}, Failed, "reservation incomplete: its creator stopped before taking every lock")
		if err != nil {
			if !errors.Is(err, ErrPhaseChanged) {
				errs = append(errs, err)
			}
			continue
		}
		out = append(out, f)
	}
	return out, errors.Join(errs...)
}

// Active returns the operation holding target's lock (the one in
// progress), without listing every operation. ok is false when the target
// is idle.
func (s *Store) Active(target string) (op Operation, ok bool, err error) {
	it, err := s.kv.Get(activeKey(target))
	if errors.Is(err, store.ErrNotFound) {
		return Operation{}, false, nil
	}
	if err != nil {
		return Operation{}, false, err
	}
	op, err = s.Get(string(it.Value))
	if errors.Is(err, store.ErrNotFound) {
		return Operation{}, false, nil // released between the two reads
	}
	if err != nil {
		return Operation{}, false, err
	}
	return op, true, nil
}

func (s *Store) releaseActive(target, id string) error {
	it, err := s.kv.Get(activeKey(target))
	if err != nil {
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		return err
	}
	if string(it.Value) != id {
		return nil // lock belongs to a different op
	}
	err = s.kv.Delete(activeKey(target), it.Revision)
	if errors.Is(err, store.ErrConflict) || errors.Is(err, store.ErrNotFound) {
		return nil
	}
	return err
}

// update applies fn to the operation and persists it with CAS, retrying on a
// concurrent modification.
func (s *Store) update(id string, fn func(*Operation) error) (Operation, error) {
	for {
		op, rev, err := s.get(id)
		if err != nil {
			return Operation{}, err
		}
		if err := fn(&op); err != nil {
			return Operation{}, err
		}
		op.UpdatedAt = s.now().UTC()
		_, err = s.put(op, rev)
		if errors.Is(err, store.ErrConflict) {
			continue
		}
		if err != nil {
			return Operation{}, err
		}
		return op, nil
	}
}

func (s *Store) get(id string) (Operation, int64, error) {
	it, err := s.kv.Get(opKey(id))
	if err != nil {
		return Operation{}, 0, err
	}
	var op Operation
	if err := json.Unmarshal(it.Value, &op); err != nil {
		return Operation{}, 0, err
	}
	return op, it.Revision, nil
}

// List returns the persisted operations.
func (s *Store) List() ([]Operation, error) {
	items, err := s.kv.List(opKey(""))
	if err != nil {
		return nil, err
	}
	ops := make([]Operation, 0, len(items))
	for _, item := range items {
		var op Operation
		if err := json.Unmarshal(item.Value, &op); err != nil {
			return nil, err
		}
		ops = append(ops, op)
	}
	return ops, nil
}

func (s *Store) put(op Operation, expectedRev int64) (int64, error) {
	b, err := json.Marshal(op)
	if err != nil {
		return 0, err
	}
	return s.kv.Put(opKey(op.ID), b, expectedRev)
}

func randID() string {
	var buf [12]byte
	_, _ = rand.Read(buf[:])
	return hex.EncodeToString(buf[:])
}
