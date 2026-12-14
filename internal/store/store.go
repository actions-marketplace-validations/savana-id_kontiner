// Package store is the control plane's key-value abstraction with
// compare-and-swap, modelled on etcd mod-revision semantics so conflicting
// mutations are rejected rather than silently overwritten. MemKV is an
// in-memory implementation for tests and single-node use; an etcd-backed
// implementation plugs in behind the same interface.
package store

import (
	"errors"
	"sort"
	"strings"
	"sync"
)

var (
	// ErrConflict means the expected revision did not match the stored one.
	ErrConflict = errors.New("store: revision conflict")
	// ErrNotFound means the key does not exist.
	ErrNotFound = errors.New("store: key not found")
)

// Item is a stored value and its revision.
type Item struct {
	Value    []byte
	Revision int64
}

// KV is a revisioned key-value store with compare-and-swap writes.
//
// expectedRev selects a write's concurrency check:
//
//	> 0  the key's current revision must equal expectedRev
//	< 0  no check
//
// The meaning of expectedRev == 0 differs by operation: for Put it is
// create-only (the key must not exist); for Delete it is no check (same as
// < 0) — there is no create-only delete. See each method for details.
type KV interface {
	Get(key string) (Item, error)
	Put(key string, value []byte, expectedRev int64) (int64, error)
	Delete(key string, expectedRev int64) error
	List(prefix string) (map[string]Item, error)
}

// MemKV is an in-memory KV safe for concurrent use.
type MemKV struct {
	mu    sync.Mutex
	rev   int64
	epoch int64 // control-plane epoch, bumped on Restore
	items map[string]Item
}

// NewMemKV returns an empty in-memory KV.
func NewMemKV() *MemKV {
	return &MemKV{items: map[string]Item{}}
}

// Get returns the item for key, or ErrNotFound.
func (m *MemKV) Get(key string) (Item, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	it, ok := m.items[key]
	if !ok {
		return Item{}, ErrNotFound
	}
	return it, nil
}

// Put writes value if the concurrency check in expectedRev passes, returning
// the new revision.
func (m *MemKV) Put(key string, value []byte, expectedRev int64) (int64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, exists := m.items[key]
	if err := checkRev(expectedRev, cur, exists); err != nil {
		return 0, err
	}
	m.rev++
	// Copy the value so callers cannot mutate stored bytes.
	v := append([]byte(nil), value...)
	m.items[key] = Item{Value: v, Revision: m.rev}
	return m.rev, nil
}

// Delete removes key. A positive expectedRev requires the current revision to
// match (else ErrConflict); expectedRev <= 0 deletes without a revision check.
// Deleting an absent key returns ErrNotFound, except that a positive
// expectedRev on an absent key returns ErrConflict.
func (m *MemKV) Delete(key string, expectedRev int64) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	cur, exists := m.items[key]
	if !exists {
		if expectedRev > 0 {
			return ErrConflict
		}
		return ErrNotFound
	}
	if expectedRev > 0 && cur.Revision != expectedRev {
		return ErrConflict
	}
	delete(m.items, key)
	return nil
}

// List returns a copy of all items whose key has the given prefix.
func (m *MemKV) List(prefix string) (map[string]Item, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	out := map[string]Item{}
	for k, it := range m.items {
		if strings.HasPrefix(k, prefix) {
			out[k] = Item{Value: append([]byte(nil), it.Value...), Revision: it.Revision}
		}
	}
	return out, nil
}

// Keys returns the sorted keys under a prefix (convenience for callers/tests).
func (m *MemKV) Keys(prefix string) []string {
	m.mu.Lock()
	defer m.mu.Unlock()
	var keys []string
	for k := range m.items {
		if strings.HasPrefix(k, prefix) {
			keys = append(keys, k)
		}
	}
	sort.Strings(keys)
	return keys
}

func checkRev(expectedRev int64, cur Item, exists bool) error {
	switch {
	case expectedRev < 0:
		return nil // upsert
	case expectedRev == 0:
		if exists {
			return ErrConflict
		}
	default:
		if !exists || cur.Revision != expectedRev {
			return ErrConflict
		}
	}
	return nil
}
