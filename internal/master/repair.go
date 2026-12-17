package master

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"sort"
	"strings"
	"time"

	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/store"
)

// RepairBackoff is how long after a Box's latest operation ended the
// controller waits before it repairs the Box on its own: a deployer or
// operator acting on it right then goes first, and a Box whose replacements
// keep failing is not re-applied in a tight loop.
var RepairBackoff = 2 * time.Minute

// RepairCaller is who the repair operations are recorded as.
const RepairCaller = "kontiner:controller/repair"

// repairBoxes re-applies a Box when an instance of its last successful
// revision failed outside any operation: typically its agent restarted (an
// upgrade, a reboot) and cleaned it up. Nothing else would place a
// replacement, so the Box would stay down until someone applied it again.
//
// The repair is an ordinary apply of the desired revision, which converges
// a proven revision by replacing its failed instances (see converge). A Box
// whose desired revision never succeeded is left to its deployer. Each set
// of failed instances is repaired at most once (the idempotency key names
// it), and not within RepairBackoff of the Box's latest operation.
func (m *Master) repairBoxes(now time.Time) error {
	all, _, err := m.assignments()
	if err != nil {
		return err
	}
	nodes, _, err := m.nodeMap()
	if err != nil {
		return err
	}
	failed := map[string][]Assignment{}
	for _, a := range all {
		if a.Stop || a.Job != "" {
			continue
		}
		if s := trusted(a, nodes); s != nil && s.Phase == instance.PhaseFailed {
			failed[a.Box] = append(failed[a.Box], a)
		}
	}
	if len(failed) == 0 {
		return nil
	}
	ops, err := m.Operations.List()
	if err != nil {
		return err
	}
	latest := map[string]operation.Operation{}
	for _, op := range ops {
		if l, ok := latest[op.Target]; !ok || op.CreatedAt.After(l.CreatedAt) {
			latest[op.Target] = op
		}
	}
	boxes := make([]string, 0, len(failed))
	for b := range failed {
		boxes = append(boxes, b)
	}
	sort.Strings(boxes)
	var errs []error
	for _, box := range boxes {
		if op, ok := latest[boxTarget(box)]; ok && (!op.Phase.Terminal() || now.Sub(op.UpdatedAt) < RepairBackoff) {
			continue
		}
		if err := m.repairBox(box, failed[box]); err != nil {
			errs = append(errs, fmt.Errorf("repair box %s: %w", box, err))
		}
	}
	return errors.Join(errs...)
}

func (m *Master) repairBox(box string, failed []Assignment) error {
	rec, err := m.GetBox(box)
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	st, err := m.BoxState(box)
	if err != nil {
		return err
	}
	if rec.Revision == 0 || st.LastSucceededRevision != rec.Revision {
		return nil
	}
	var ids []string
	for _, a := range failed {
		if rec.current(a) {
			ids = append(ids, a.InstanceID)
		}
	}
	if len(ids) == 0 {
		return nil // instances of an older revision: the next apply removes them
	}
	sort.Strings(ids)
	sum := sha256.Sum256([]byte(strings.Join(ids, ",")))
	key := fmt.Sprintf("repair/%s@%d/%s", box, rec.Revision, hex.EncodeToString(sum[:8]))
	b := rec.Bundle
	// keepScaled false: the stored bundle already holds the replica counts
	// in effect, so the repair records no new revision.
	_, err = m.applyBox(&b, key, RepairCaller, false)
	if errors.Is(err, operation.ErrTargetBusy) {
		return nil // an operation started meanwhile; it converges the Box
	}
	return err
}
