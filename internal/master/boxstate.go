package master

import (
	"encoding/json"
	"errors"
	"fmt"
	"sort"

	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/store"
)

// BoxState is what the controller knows about a Box beyond its desired
// revision: the last revision that rolled out successfully.
type BoxState struct {
	LastSucceededRevision int64  `json:"lastSucceededRevision,omitempty"`
	LastSucceededOp       string `json:"lastSucceededOperation,omitempty"`
}

// InstanceView is one instance as seen in the Box status.
type InstanceView struct {
	ID       string `json:"id"`
	Workload string `json:"workload"`
	Revision int64  `json:"revision"`
	Node     string `json:"node"`
	Phase    string `json:"phase"`
	Ready    bool   `json:"ready"`
	Stopping bool   `json:"stopping,omitempty"`
}

// BoxStatus is the desired revision, the last successful one, the latest
// operation, and the instances actually assigned.
type BoxStatus struct {
	BoxRecord
	BoxState
	LastOperation      string         `json:"lastOperation,omitempty"`
	LastOperationPhase string         `json:"lastOperationPhase,omitempty"`
	Instances          []InstanceView `json:"instances"`
}

func boxStateKey(box string) string { return "boxstate/" + box }

// BoxState returns the recorded state of a Box (zero if none yet).
func (m *Master) BoxState(box string) (BoxState, error) {
	it, err := m.KV.Get(boxStateKey(box))
	if errors.Is(err, store.ErrNotFound) {
		return BoxState{}, nil
	}
	if err != nil {
		return BoxState{}, err
	}
	var s BoxState
	err = json.Unmarshal(it.Value, &s)
	return s, err
}

func (m *Master) recordSuccess(box string, rev int64, opID string) error {
	raw, _ := json.Marshal(BoxState{LastSucceededRevision: rev, LastSucceededOp: opID})
	_, err := m.KV.Put(boxStateKey(box), raw, -1)
	return err
}

// BoxRevision returns one revision of a Box from history.
func (m *Master) BoxRevision(box string, rev int64) (BoxRecord, error) {
	it, err := m.KV.Get(boxRevKey(box, rev))
	if err != nil {
		return BoxRecord{}, fmt.Errorf("box %s revision %d: %w", box, rev, err)
	}
	var rec BoxRecord
	err = json.Unmarshal(it.Value, &rec)
	return rec, err
}

// GetBoxStatus returns the desired and actual state of a Box.
func (m *Master) GetBoxStatus(box string) (BoxStatus, error) {
	rec, err := m.GetBox(box)
	if err != nil {
		return BoxStatus{}, err
	}
	st, err := m.BoxState(box)
	if err != nil {
		return BoxStatus{}, err
	}
	out := BoxStatus{BoxRecord: rec, BoxState: st, Instances: []InstanceView{}}
	all, _, err := m.assignments()
	if err != nil {
		return BoxStatus{}, err
	}
	nodes, _, err := m.nodeMap()
	if err != nil {
		return BoxStatus{}, err
	}
	for _, a := range all {
		if a.Box != box {
			continue
		}
		v := InstanceView{ID: a.InstanceID, Workload: a.Workload, Revision: a.RevisionNum, Node: a.Node,
			Phase: "Assigned", Ready: ready(a, nodes), Stopping: a.Stop}
		if s := trusted(a, nodes); s != nil {
			v.Phase = string(s.Phase)
		}
		out.Instances = append(out.Instances, v)
	}
	sort.Slice(out.Instances, func(i, j int) bool { return out.Instances[i].ID < out.Instances[j].ID })
	ops, err := m.Operations.List()
	if err != nil {
		return BoxStatus{}, err
	}
	var latest *operation.Operation
	for i := range ops {
		if ops[i].Target == boxTarget(box) && (latest == nil || ops[i].CreatedAt.After(latest.CreatedAt)) {
			latest = &ops[i]
		}
	}
	if latest != nil {
		out.LastOperation, out.LastOperationPhase = latest.ID, string(latest.Phase)
	}
	return out, nil
}

// ErrNoRollbackTarget means there is no earlier revision to roll back to.
var ErrNoRollbackTarget = errors.New("master: no revision to roll back to")

// RollbackBox applies an earlier revision of a Box again as a new apply
// operation (recorded as a new revision with the old content). toRevision 0
// means the last successful revision other than the current desired one.
func (m *Master) RollbackBox(box string, toRevision int64, idempotencyKey, caller string) (ApplyResult, error) {
	cur, err := m.GetBox(box)
	if err != nil {
		return ApplyResult{}, err
	}
	if toRevision == 0 {
		st, err := m.BoxState(box)
		if err != nil {
			return ApplyResult{}, err
		}
		toRevision = st.LastSucceededRevision
		if toRevision == 0 || (toRevision == cur.Revision && cur.Revision > 0) {
			return ApplyResult{}, fmt.Errorf("%w: box %s has no successful revision other than the current one; pass a revision", ErrNoRollbackTarget, box)
		}
	}
	target, err := m.BoxRevision(box, toRevision)
	if err != nil {
		return ApplyResult{}, err
	}
	b := target.Bundle
	return m.ApplyBox(&b, idempotencyKey, caller)
}
