package master

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/store"
	"github.com/savana-id/kontiner/internal/volume"
)

// After a restore the state can be older than the cluster: a volume moved
// after the backup is recorded on its old node, an instance started after the
// backup is unknown. Until every worker has resynced and reported the volume
// copies it actually holds, workloads with volumes are not activated and no
// volume copy is deleted (DESIGN: reconcile actual ownership before new
// placement).
//
// The hold is a record in the restored state. While it exists:
//   - the controller places no new instance with volumes;
//   - workers do not start an instance with volumes that is not already
//     running there, and skip move cleanup (they learn of the hold in their
//     assignment list; an agent without FeatureRestoreHold is sent no
//     assignment with volumes at all);
//   - each worker confirms once it runs nothing the restored state does not
//     list, reporting the volume copies it holds.
//
// The hold lifts by itself when every unfenced node has confirmed and the
// copies agree with the restored state (see RestoreHoldStatus.Conflicts).
// Otherwise an operator resolves the conflicts, or fences a node that is
// gone, or releases it with force.

const restoreHoldKey = "restore-hold"

// RestoreHold is the hold record.
type RestoreHold struct {
	Epoch     int64                       `json:"epoch"`
	At        time.Time                   `json:"at"`
	Confirmed map[string]HoldConfirmation `json:"confirmed,omitempty"`
}

// HoldConfirmation is a node's report after resyncing to the restored state.
type HoldConfirmation struct {
	At      time.Time `json:"at"`
	Volumes []string  `json:"volumes"`
}

// RestoreHoldStatus is the hold and what keeps it.
type RestoreHoldStatus struct {
	Active bool         `json:"active"`
	Hold   *RestoreHold `json:"hold,omitempty"`
	// Waiting are unfenced nodes that have not confirmed yet.
	Waiting []string `json:"waiting,omitempty"`
	// Conflicts are disagreements between the copies the nodes hold and the
	// restored state, each needing an operator decision.
	Conflicts []string `json:"conflicts,omitempty"`
}

// Clear reports whether the hold may lift.
func (s RestoreHoldStatus) Clear() bool { return len(s.Waiting) == 0 && len(s.Conflicts) == 0 }

// ErrHoldNotClear means a release without force was refused.
var ErrHoldNotClear = errors.New("master: the restore hold is not clear")

// beginRestoreHold writes the hold into a freshly restored store.
func beginRestoreHold(kv store.KV, epoch int64, now time.Time) error {
	raw, err := json.Marshal(RestoreHold{Epoch: epoch, At: now.UTC()})
	if err != nil {
		return err
	}
	_, err = kv.Put(restoreHoldKey, raw, -1)
	return err
}

func (m *Master) restoreHold() (*RestoreHold, int64, error) {
	it, err := m.KV.Get(restoreHoldKey)
	if errors.Is(err, store.ErrNotFound) {
		return nil, 0, nil
	}
	if err != nil {
		return nil, 0, err
	}
	var h RestoreHold
	if err := json.Unmarshal(it.Value, &h); err != nil {
		return nil, 0, err
	}
	return &h, it.Revision, nil
}

// RestoreHoldActive reports whether the hold is in force.
func (m *Master) RestoreHoldActive() (bool, error) {
	h, _, err := m.restoreHold()
	return h != nil, err
}

// ConfirmAfterRestore records that node runs nothing the restored state does
// not list (unlisted is empty: instances still running or not yet unmounted
// there) and holds the volume copies vols. It does nothing without a hold,
// and nothing while unlisted is not empty or vols is unknown (nil).
func (m *Master) ConfirmAfterRestore(node string, unlisted, vols []string, now time.Time) error {
	if len(unlisted) > 0 || vols == nil {
		return nil
	}
	for {
		h, rev, err := m.restoreHold()
		if err != nil || h == nil {
			return err
		}
		v := append([]string{}, vols...)
		sort.Strings(v)
		if c, ok := h.Confirmed[node]; ok && equalStrings(c.Volumes, v) {
			return nil
		}
		if h.Confirmed == nil {
			h.Confirmed = map[string]HoldConfirmation{}
		}
		h.Confirmed[node] = HoldConfirmation{At: now.UTC(), Volumes: v}
		raw, err := json.Marshal(h)
		if err != nil {
			return err
		}
		_, err = m.KV.Put(restoreHoldKey, raw, rev)
		if errors.Is(err, store.ErrConflict) {
			continue
		}
		return err
	}
}

// RestoreHoldStatus reports the hold, the nodes it waits for, and the
// conflicts that keep it.
func (m *Master) RestoreHoldStatus() (RestoreHoldStatus, error) {
	h, _, err := m.restoreHold()
	if err != nil || h == nil {
		return RestoreHoldStatus{}, err
	}
	st := RestoreHoldStatus{Active: true, Hold: h}
	nodes, err := m.Nodes.List()
	if err != nil {
		return st, err
	}
	holders := map[string][]string{} // volume -> confirmed nodes holding a copy
	for _, n := range nodes {
		if n.Fenced {
			continue // its writers are covered by the fence and its evidence
		}
		c, ok := h.Confirmed[n.Name]
		if !ok {
			st.Waiting = append(st.Waiting, n.Name)
			continue
		}
		for _, v := range c.Volumes {
			holders[v] = append(holders[v], n.Name)
		}
	}
	all, _, err := m.assignments()
	if err != nil {
		return st, err
	}
	// Where the restored state runs each volume.
	usedOn := map[string]map[string]bool{}
	for _, a := range all {
		if a.Stop {
			continue
		}
		for _, v := range a.Volumes {
			if usedOn[v] == nil {
				usedOn[v] = map[string]bool{}
			}
			usedOn[v][a.Node] = true
		}
	}
	names := map[string]bool{}
	for v := range holders {
		names[v] = true
	}
	for v := range usedOn {
		names[v] = true
	}
	sorted := make([]string, 0, len(names))
	for v := range names {
		sorted = append(sorted, v)
	}
	sort.Strings(sorted)
	confirmed := func(node string) bool { _, ok := h.Confirmed[node]; return ok }
	for _, v := range sorted {
		hs := holders[v]
		sort.Strings(hs)
		if len(hs) > 1 {
			st.Conflicts = append(st.Conflicts, fmt.Sprintf("volume %s: copies on %v; keep the newest, delete the others (or move it), then release", v, hs))
			continue
		}
		o, owned, err := volume.LoadOwnership(m.KV, v)
		if err != nil {
			return st, err
		}
		if owned && len(hs) == 1 && hs[0] != o.Owner {
			st.Conflicts = append(st.Conflicts, fmt.Sprintf("volume %s: the restored state records %s as owner (generation %d), but the copy is on %s", v, o.Owner, o.Generation, hs[0]))
			continue
		}
		for node := range usedOn[v] {
			if confirmed(node) && !contains(hs, node) && len(hs) > 0 {
				st.Conflicts = append(st.Conflicts, fmt.Sprintf("volume %s: the restored state runs it on %s, but the copy is on %s", v, node, hs[0]))
			}
		}
	}
	return st, nil
}

// ReleaseRestoreHold lifts the hold: when it is clear, or with force (an
// operator who has checked the conflicts). It returns the status before.
func (m *Master) ReleaseRestoreHold(force bool) (RestoreHoldStatus, error) {
	st, err := m.RestoreHoldStatus()
	if err != nil || !st.Active {
		return st, err
	}
	if !st.Clear() && !force {
		return st, fmt.Errorf("%w: waiting for %v; conflicts: %v", ErrHoldNotClear, st.Waiting, st.Conflicts)
	}
	_, rev, err := m.restoreHold()
	if err != nil {
		return st, err
	}
	if err := m.KV.Delete(restoreHoldKey, rev); err != nil && !errors.Is(err, store.ErrNotFound) {
		return st, err
	}
	m.notifyAll()
	return st, nil
}

// reconcileRestoreHold lifts a clear hold.
func (m *Master) reconcileRestoreHold() error {
	st, err := m.RestoreHoldStatus()
	if err != nil || !st.Active || !st.Clear() {
		return err
	}
	_, err = m.ReleaseRestoreHold(false)
	if errors.Is(err, store.ErrConflict) {
		return nil // a confirmation landed meanwhile; next pass
	}
	return err
}

// heldFor filters a node's assignments during a hold for an agent that does
// not honour it: such an agent gets no assignment with volumes, so it starts
// none (and stops any it runs).
func heldFor(n cluster.Node, as []Assignment) []Assignment {
	if n.HasFeature(cluster.FeatureRestoreHold) {
		return as
	}
	out := as[:0:0]
	for _, a := range as {
		if len(a.Volumes) == 0 || a.Stop {
			out = append(out, a)
		}
	}
	return out
}

// HeldAssignments is NodeAssignments during a restore hold: the list a
// worker is sent, and whether the hold is in force.
func (m *Master) HeldAssignments(node string) ([]Assignment, bool, error) {
	as, err := m.NodeAssignments(node)
	if err != nil {
		return nil, false, err
	}
	held, err := m.RestoreHoldActive()
	if err != nil || !held {
		return as, false, err
	}
	n, err := m.Nodes.Get(node)
	if err != nil {
		return nil, true, err
	}
	return heldFor(n, as), true, nil
}

func equalStrings(a, b []string) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}

func contains(xs []string, x string) bool {
	for _, y := range xs {
		if y == x {
			return true
		}
	}
	return false
}

// notifyAll queues every Box with an operation in progress.
func (m *Master) notifyAll() {
	boxes, err := m.OpenBoxes()
	if err != nil {
		return // the controller's periodic resync picks them up
	}
	for _, b := range boxes {
		m.notify(b)
	}
}
