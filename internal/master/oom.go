package master

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/store"
	"github.com/savana-id/kontiner/sdk"
)

// OOMKill is the last time that an instance of a workload was killed for using
// more memory than its limit. It is kept apart from the instance, which is
// replaced and forgotten within seconds.
type OOMKill struct {
	Instance string `json:"instance"`
	Node     string `json:"node"`
	Revision int64  `json:"revision"`
	// ReportedAt is when the master first heard of it, by its own clock. A
	// worker that could not reach the master reports it late.
	ReportedAt time.Time `json:"reportedAt"`
}

func oomPrefix(box string) string { return "oom/" + box + "/" }

// recordOOM keeps a kill that a worker reports for the first time and marks a,
// which the caller writes next. A worker repeats its reports, so without the
// mark an older kill would take the place of a newer one. CronJob runs are left
// out: their history has the reason.
func (m *Master) recordOOM(a *Assignment, r InstanceStatus) error {
	if a.Job != "" || r.Phase != instance.PhaseFailed || r.Exit == nil || !r.Exit.OOMKilled || a.OOMRecorded {
		return nil
	}
	raw, err := json.Marshal(OOMKill{Instance: a.InstanceID, Node: a.Node, Revision: a.RevisionNum, ReportedAt: r.ReportedAt})
	if err != nil {
		return err
	}
	a.OOMRecorded = true
	_, err = m.KV.Put(oomPrefix(a.Box)+a.Workload, raw, -1)
	return err
}

// lastOOMs returns the last kill of each workload, by "BOX/WORKLOAD".
func (m *Master) lastOOMs() (map[string]*OOMKill, error) {
	items, err := m.KV.List("oom/")
	if err != nil {
		return nil, err
	}
	out := map[string]*OOMKill{}
	for key, it := range items {
		var k OOMKill
		if err := json.Unmarshal(it.Value, &k); err != nil {
			return nil, err
		}
		out[key[len("oom/"):]] = &k
	}
	return out, nil
}

// oomEvents returns the last kill of each workload of a Box as events.
func (m *Master) oomEvents(box string) ([]BoxEvent, error) {
	items, err := m.KV.List(oomPrefix(box))
	if err != nil {
		return nil, err
	}
	var out []BoxEvent
	for _, key := range slices.Sorted(maps.Keys(items)) {
		var k OOMKill
		if err := json.Unmarshal(items[key].Value, &k); err != nil {
			return nil, err
		}
		out = append(out, BoxEvent{Time: k.ReportedAt, Type: sdk.EventOutOfMemory,
			Message: fmt.Sprintf("Workload %s: instance %s on %s was killed for using more memory than its limit", key[len(oomPrefix(box)):], k.Instance, k.Node)})
	}
	return out, nil
}

// forgetOOMs removes the kills of a Box that is deleted.
func (m *Master) forgetOOMs(box string) error {
	items, err := m.KV.List(oomPrefix(box))
	if err != nil {
		return err
	}
	for key := range items {
		if err := m.KV.Delete(key, -1); err != nil && !errors.Is(err, store.ErrNotFound) {
			return err
		}
	}
	return nil
}
