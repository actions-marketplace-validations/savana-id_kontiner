package master

import (
	"encoding/json"
	"sort"
	"strings"
	"time"

	"github.com/savana-id/kontiner/internal/operation"
)

// BoxSummary is one row of the Box list.
type BoxSummary struct {
	Name                  string    `json:"name"`
	Revision              int64     `json:"revision"`
	LastSucceededRevision int64     `json:"lastSucceededRevision,omitempty"`
	LastOperation         string    `json:"lastOperation,omitempty"`
	LastOperationPhase    string    `json:"lastOperationPhase,omitempty"`
	Instances             int       `json:"instances"`
	Ready                 int       `json:"ready"`
	UpdatedAt             time.Time `json:"updatedAt"`
}

// ListBoxes summarizes every Box, sorted by name. It reads each kind of
// record once, so its cost does not grow with Boxes times instances.
func (m *Master) ListBoxes() ([]BoxSummary, error) {
	recs, err := m.KV.List("boxes/")
	if err != nil {
		return nil, err
	}
	byName := map[string]*BoxSummary{}
	out := make([]BoxSummary, 0, len(recs))
	for _, it := range recs {
		var rec BoxRecord
		if err := json.Unmarshal(it.Value, &rec); err != nil {
			return nil, err
		}
		out = append(out, BoxSummary{Name: rec.Name, Revision: rec.Revision, UpdatedAt: rec.UpdatedAt})
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	states, err := m.KV.List(boxStateKey(""))
	if err != nil {
		return nil, err
	}
	for i := range out {
		byName[out[i].Name] = &out[i]
		it, ok := states[boxStateKey(out[i].Name)]
		if !ok {
			continue // none yet
		}
		var st BoxState
		if err := json.Unmarshal(it.Value, &st); err != nil {
			return nil, err
		}
		out[i].LastSucceededRevision = st.LastSucceededRevision
	}
	all, _, err := m.assignments()
	if err != nil {
		return nil, err
	}
	nodes, _, err := m.nodeMap()
	if err != nil {
		return nil, err
	}
	for _, a := range all {
		b := byName[a.Box]
		if b == nil || a.Stop {
			continue
		}
		b.Instances++
		if ready(a, nodes) {
			b.Ready++
		}
	}
	ops, err := m.Operations.List()
	if err != nil {
		return nil, err
	}
	latest := map[string]operation.Operation{}
	for _, op := range ops {
		name, ok := strings.CutPrefix(op.Target, "box/")
		if !ok || byName[name] == nil {
			continue
		}
		if cur, seen := latest[name]; !seen || op.CreatedAt.After(cur.CreatedAt) {
			latest[name] = op
		}
	}
	for name, op := range latest {
		byName[name].LastOperation, byName[name].LastOperationPhase = op.ID, string(op.Phase)
	}
	return out, nil
}
