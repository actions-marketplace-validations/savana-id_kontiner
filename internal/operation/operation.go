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
	"time"

	"github.com/savana-id/kontiner/internal/store"
)

// ErrTargetBusy means the target already has an operation in progress.
var ErrTargetBusy = errors.New("operation: target has an operation in progress")

// ErrIdempotencyMismatch means an idempotency key was reused for a request that
// differs from the one that first created it (different type or target). The
// caller must use a fresh key for a genuinely different request.
var ErrIdempotencyMismatch = errors.New("operation: idempotency key reused with a different request")

// sameRequest reports whether op was created by the same logical request.
func sameRequest(op Operation, opType, target string) bool {
	return op.Type == opType && op.Target == target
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
	ID             string     `json:"id"`
	Type           string     `json:"type"`
	Target         string     `json:"target"`
	IdempotencyKey string     `json:"idempotencyKey,omitempty"`
	Phase          Phase      `json:"phase"`
	Reason         string     `json:"reason,omitempty"`
	Progress       []Progress `json:"progress,omitempty"`
	CreatedAt      time.Time  `json:"createdAt"`
	UpdatedAt      time.Time  `json:"updatedAt"`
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
	if idempotencyKey != "" {
		if op, err := s.byIdempotency(idempotencyKey); err == nil {
			if !sameRequest(op, opType, target) {
				return Operation{}, ErrIdempotencyMismatch
			}
			return op, nil
		} else if !errors.Is(err, store.ErrNotFound) {
			return Operation{}, err
		}
	}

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
			IdempotencyKey: idempotencyKey,
			Phase:          Pending,
			CreatedAt:      now,
			UpdatedAt:      now,
		}
		if _, err := s.put(op, 0); err != nil {
			return Operation{}, err
		}

		_, err := s.kv.Put(activeKey(target), []byte(id), 0) // create-only lock
		if err == nil {
			if idempotencyKey != "" {
				if _, ierr := s.kv.Put(idemKey(idempotencyKey), []byte(id), 0); ierr != nil {
					if errors.Is(ierr, store.ErrConflict) {
						// Another op already claimed this key: abandon ours.
						s.discard(id)
						_ = s.releaseActive(target, id)
						if existing, berr := s.byIdempotency(idempotencyKey); berr == nil {
							if !sameRequest(existing, opType, target) {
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
		if idempotencyKey != "" && holder.IdempotencyKey == idempotencyKey {
			s.discard(id)
			if !sameRequest(holder, opType, target) {
				return Operation{}, ErrIdempotencyMismatch
			}
			return holder, nil // same logical operation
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
	op, err := s.update(id, func(op *Operation) error {
		op.Progress = append(op.Progress, Progress{Time: s.now().UTC(), Message: "phase -> " + string(phase)})
		op.Phase = phase
		op.Reason = reason
		return nil
	})
	if err != nil {
		return Operation{}, err
	}
	if phase.Terminal() {
		if err := s.releaseActive(op.Target, op.ID); err != nil {
			return Operation{}, err
		}
	}
	return op, nil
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
