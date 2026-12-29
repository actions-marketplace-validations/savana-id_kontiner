package volume

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"

	"github.com/savana-id/kontiner/internal/store"
)

// LoadOwnership returns a volume's authoritative ownership record. ok is
// false when the volume has never been moved (its local metadata is then
// authoritative).
func LoadOwnership(kv store.KV, name string) (o Ownership, ok bool, err error) {
	it, err := kv.Get(ownerKey(name))
	if errors.Is(err, store.ErrNotFound) {
		return Ownership{}, false, nil
	}
	if err != nil {
		return Ownership{}, false, err
	}
	if err := json.Unmarshal(it.Value, &o); err != nil {
		return Ownership{}, false, fmt.Errorf("ownership of %s: %w", name, err)
	}
	return o, true, nil
}

// OwnerLookup returns a volume's ownership record; ok false means it has
// none (never moved).
type OwnerLookup func(name string) (o Ownership, ok bool, err error)

// KVOwners looks ownership up in the control-plane store.
func KVOwners(kv store.KV) OwnerLookup {
	return func(name string) (Ownership, bool, error) { return LoadOwnership(kv, name) }
}

// Cleanup is one action (or refusal) of ReconcileMoves.
type Cleanup struct {
	Volume string
	Action string // what was done, or why nothing was
	Done   bool   // false: left alone for an operator or a later pass
	// Moving: left alone because the move is running, which is no problem.
	Moving bool
}

// ReconcileMoves finishes or rolls back moves that were interrupted on this
// node (crash, lost commit response, aborted operation), based on the
// authoritative ownership record:
//
//   - staging copies, transfer snapshots, and source writer holds of moves
//     that are no longer running are removed;
//   - a copy this node holds of a volume another node owns is deleted: the
//     source after a committed move, or a destination whose commit never
//     applied. Never while an instance or a running move holds the volume.
//
// active reports whether a move operation is still running; its leftovers
// are not touched. When the ownership record cannot be read, the volume is
// left alone: deleting on an uncertain answer could destroy the only copy.
func (s Store) ReconcileMoves(ctx context.Context, node string, owner OwnerLookup, snap Snapshotter, active func(opID string) bool) ([]Cleanup, error) {
	ents, err := os.ReadDir(s.root)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var out []Cleanup
	var errs []error
	note := func(name, action string, done bool) {
		out = append(out, Cleanup{Volume: name, Action: action, Done: done})
	}
	for _, e := range ents {
		name := e.Name()
		if !e.IsDir() || !nameRE.MatchString(name) {
			continue
		}
		rec, known, err := owner(name)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			note(name, "ownership unreadable; nothing done", false)
			continue
		}
		running := false
		// Leftovers of moves that are no longer running.
		dirEnts, err := os.ReadDir(filepath.Join(s.root, name))
		if err != nil {
			errs = append(errs, err)
			continue
		}
		for _, d := range dirEnts {
			n := d.Name()
			var op string
			switch {
			case strings.HasPrefix(n, "staging-"):
				// staging-<op>, or staging-<op>.recv while receiving
				op = strings.TrimSuffix(strings.TrimPrefix(n, "staging-"), ".recv")
			case strings.HasPrefix(n, "snap-move-"):
				op = strings.TrimPrefix(n, "snap-move-")
			default:
				continue
			}
			if active(op) {
				running = true
				continue
			}
			p := filepath.Join(s.root, name, n)
			if strings.HasPrefix(n, "snap-move-") {
				err = snap.DeleteSnapshot(ctx, p)
			} else {
				err = s.removeReceived(ctx, p)
			}
			if err != nil {
				errs = append(errs, err)
				continue
			}
			note(name, "removed "+n+" of finished move "+op, true)
		}
		holder, err := s.Writer(name)
		if err != nil {
			errs = append(errs, fmt.Errorf("%s: %w", name, err))
			note(name, "writer reservation unreadable; nothing done", false)
			continue
		}
		if op, ok := strings.CutPrefix(holder, "move/"); ok {
			if active(op) {
				running = true
			} else if err := s.Release(name, holder); err != nil {
				errs = append(errs, err)
			} else {
				note(name, "released hold of finished move "+op, true)
				holder = ""
			}
		}

		meta, merr := s.Get(name)
		hasData := merr == nil
		if hasData && meta.PendingMove != "" && active(meta.PendingMove) {
			running = true // received, and not committed yet
		}
		switch {
		case !known:
			// Never moved: the local copy is the volume.
		case rec.Owner == node && !hasData:
			note(name, fmt.Sprintf("owned by this node (generation %d) but its data is missing", rec.Generation), false)
		case rec.Owner == node && meta.Generation == rec.Generation:
			if meta.PendingMove != "" {
				// The commit applied but its confirmation was not written.
				meta.PendingMove = ""
				if err := s.writeMeta(meta); err != nil {
					errs = append(errs, err)
					continue
				}
				note(name, fmt.Sprintf("confirmed as owner at generation %d", rec.Generation), true)
			}
		case rec.Owner == node:
			note(name, fmt.Sprintf("owned by this node at generation %d but the local copy is generation %d", rec.Generation, meta.Generation), false)
		case !hasData:
			// No data: only an empty volume directory may remain.
			if !running {
				if rest, _ := os.ReadDir(filepath.Join(s.root, name)); len(rest) == 0 {
					_ = os.Remove(filepath.Join(s.root, name))
				}
			}
		case running:
			out = append(out, Cleanup{Volume: name, Action: "copy of a volume owned by " + rec.Owner + "; a move is running, left alone", Moving: true})
		case holder != "":
			note(name, fmt.Sprintf("stale copy (owned by %s at generation %d) is in use by %s: stop it; not deleted", rec.Owner, rec.Generation, holder), false)
		case meta.PendingMove == "" && meta.Generation >= rec.Generation:
			// Not older than the record yet owned elsewhere: the record went
			// backwards (a restored control plane) or two copies claim one
			// generation. This may be the newest data; never delete it.
			note(name, fmt.Sprintf("copy at generation %d is not older than the record (%s at generation %d): conflict, not deleted", meta.Generation, rec.Owner, rec.Generation), false)
		default:
			// An older copy (the source after a committed move), or one
			// received by a move whose commit never applied.
			why := "older"
			if meta.PendingMove != "" {
				why = "uncommitted move " + meta.PendingMove
			}
			if err := s.Delete(ctx, name); err != nil {
				errs = append(errs, err)
				continue
			}
			note(name, fmt.Sprintf("deleted stale copy (%s, generation %d; owned by %s at generation %d)", why, meta.Generation, rec.Owner, rec.Generation), true)
		}
	}
	sort.SliceStable(out, func(i, j int) bool { return out[i].Volume < out[j].Volume })
	return out, errors.Join(errs...)
}
