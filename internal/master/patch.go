package master

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/store"
)

// ErrStaleRevision: the caller's base revision is no longer the Box's
// desired one (someone else changed the Box in between).
var ErrStaleRevision = errors.New("the Box has changed since that revision")

func staleRevision(rec BoxRecord, ifRevision int64) error {
	if ifRevision == 0 {
		return fmt.Errorf("%w: it exists now, at revision %d", ErrStaleRevision, rec.Revision)
	}
	return fmt.Errorf("%w: it is at revision %d, not %d", ErrStaleRevision, rec.Revision, ifRevision)
}

// stale reports whether rec is not what the caller decided on.
func (o origin) stale(rec BoxRecord) bool {
	return o.ifNew && rec.Revision != 0 || o.ifRevision != 0 && rec.Revision != o.ifRevision
}

// checkRevision refuses a change of rec that is only for ifRevision (0: any),
// before an operation is started for it. recordApply checks again, when nothing
// else can change the Box. A retry of the request that recorded rec passes: it
// gets its operation back.
func (m *Master) checkRevision(rec BoxRecord, ifRevision int64, idempotencyKey, caller string) error {
	if ifRevision == 0 || rec.Revision == ifRevision {
		return nil
	}
	return m.checkRetry(rec, ifRevision, idempotencyKey, caller)
}

// checkRetry passes only the retry of the request that recorded rec.
func (m *Master) checkRetry(rec BoxRecord, ifRevision int64, idempotencyKey, caller string) error {
	if idempotencyKey != "" && rec.Operation != "" {
		if op, err := m.Operations.Get(rec.Operation); err == nil && op.IdempotencyKey == idempotencyKey && op.Caller == caller {
			return nil
		}
	}
	return staleRevision(rec, ifRevision)
}

// ErrInvalidPatch: the patch is not a JSON object, or leaves a spec that
// does not decode.
var ErrInvalidPatch = errors.New("invalid workload patch")

// PatchWorkload changes one workload of a Box's desired revision with a JSON
// merge patch (RFC 7386) on its spec, then applies the result as a new
// revision through the usual apply: instances whose spec changed (image,
// env, files, resources, ...) are replaced by a gradual rollout, while a
// change of replicas only adds or stops instances. ifRevision, when not 0,
// must be the Box's current desired revision. A patch that changes nothing
// records no revision (ApplyResult.Changed is false).
func (m *Master) PatchWorkload(box, workload string, patch []byte, ifRevision int64, idempotencyKey, caller string) (ApplyResult, error) {
	return m.patchWorkload(box, workload, patch, ifRevision, idempotencyKey, caller, origin{action: ActionChange})
}

func (m *Master) patchWorkload(box, workload string, patch []byte, ifRevision int64, idempotencyKey, caller string, from origin) (ApplyResult, error) {
	rec, _, err := m.getBox(box)
	if err != nil {
		return ApplyResult{}, err
	}
	if err := m.checkRevision(rec, ifRevision, idempotencyKey, caller); err != nil {
		return ApplyResult{}, err
	}
	from.ifRevision = ifRevision
	// Work on a copy: rec is the recorded state.
	var b manifest.Bundle
	raw, _ := json.Marshal(rec.Bundle)
	if err := json.Unmarshal(raw, &b); err != nil {
		return ApplyResult{}, err
	}
	i := -1
	for j, w := range b.Workloads {
		if w.Name == workload {
			i = j
		}
	}
	if i < 0 {
		return ApplyResult{}, fmt.Errorf("box %s has no workload %s: %w", box, workload, store.ErrNotFound)
	}
	if plugin, ok := b.Agent(workload); ok {
		return ApplyResult{}, fmt.Errorf("%w: workload %s is the agent of plugin %s, which manages it", ErrInvalidPatch, workload, plugin)
	}
	var p any
	if err := json.Unmarshal(patch, &p); err != nil {
		return ApplyResult{}, fmt.Errorf("%w: %v", ErrInvalidPatch, err)
	}
	if _, ok := p.(map[string]any); !ok {
		return ApplyResult{}, fmt.Errorf("%w: the patch must be a JSON object of spec fields", ErrInvalidPatch)
	}
	var cur any
	raw, _ = json.Marshal(b.Workloads[i].Spec)
	_ = json.Unmarshal(raw, &cur)
	raw, _ = json.Marshal(mergePatch(cur, p))
	var spec manifest.WorkloadSpec
	dec := json.NewDecoder(bytes.NewReader(raw))
	dec.DisallowUnknownFields()
	if err := dec.Decode(&spec); err != nil {
		return ApplyResult{}, fmt.Errorf("%w: %v", ErrInvalidPatch, err)
	}
	b.Workloads[i].Spec = spec
	if err := manifest.Validate(&b); err != nil {
		return ApplyResult{}, err
	}
	return m.applyBox(&b, idempotencyKey, caller, false, from)
}

// mergePatch applies an RFC 7386 JSON merge patch: objects merge key by
// key, null removes a key, anything else (lists too) replaces.
func mergePatch(target, patch any) any {
	pm, ok := patch.(map[string]any)
	if !ok {
		return patch
	}
	tm, ok := target.(map[string]any)
	if !ok {
		tm = map[string]any{}
	}
	for k, v := range pm {
		if v == nil {
			delete(tm, k)
		} else {
			tm[k] = mergePatch(tm[k], v)
		}
	}
	return tm
}
