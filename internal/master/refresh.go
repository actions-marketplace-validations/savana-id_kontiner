package master

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/store"
	"github.com/savana-id/kontiner/sdk"
)

// A workload's spec pins what it was rolled out with: its Configs' contents
// (ConfigFiles, ConfigEnv) and a fingerprint of each Secret it uses
// (SecretVersions). Writing a Config or a Secret calls RefreshBox, which
// re-applies the Box when that changed, so the workloads using it are
// rolled out like after any other spec change.

// RefreshCaller is who refreshes retried by the controller are recorded as.
const RefreshCaller = "kontiner:controller/refresh"

const refreshPrefix = "refresh/"

// resolveRefs returns b with its workloads' Configs and Secret fingerprints
// as stored now (override stands for the stored Config of its name).
func (m *Master) resolveRefs(b *manifest.Bundle, override *sdk.BoxConfig) (*manifest.Bundle, error) {
	b, err := m.withConfigs(b, override)
	if err != nil {
		return nil, err
	}
	return m.withSecretVersions(b)
}

// withSecretVersions sets each workload's SecretVersions. A Secret that
// does not exist yet has no entry: creating it changes the spec too.
func (m *Master) withSecretVersions(b *manifest.Bundle) (*manifest.Bundle, error) {
	uses := false
	for _, w := range b.Workloads {
		if len(w.Spec.Secrets)+len(w.Spec.SecretEnvFrom)+len(w.Spec.SecretVersions) > 0 {
			uses = true
		}
	}
	if !uses {
		return b, nil
	}
	c := *b
	c.Workloads = append([]manifest.Named[manifest.WorkloadSpec](nil), b.Workloads...)
	cache := map[string]string{}
	version := func(name string) (string, error) {
		if v, ok := cache[name]; ok {
			return v, nil
		}
		it, err := m.KV.Get(secretPrefix(b.Box) + name)
		if errors.Is(err, store.ErrNotFound) {
			cache[name] = ""
			return "", nil
		}
		if err != nil {
			return "", err
		}
		var rec storedSecret
		if err := json.Unmarshal(it.Value, &rec); err != nil {
			return "", err
		}
		// The ciphertext has a random nonce: it changes on every write
		// (and a write happens only when the values change), and its hash
		// says nothing about the values.
		sum := sha256.Sum256(rec.Ciphertext)
		cache[name] = hex.EncodeToString(sum[:8])
		return cache[name], nil
	}
	for i, w := range c.Workloads {
		var versions map[string]string
		refs := make([]string, 0, len(w.Spec.Secrets)+len(w.Spec.SecretEnvFrom))
		for _, s := range w.Spec.Secrets {
			refs = append(refs, s.Ref)
		}
		for _, s := range w.Spec.SecretEnvFrom {
			refs = append(refs, s.Ref)
		}
		for _, ref := range refs {
			if !manifest.ValidName(ref) {
				continue // a legacy reference, not a Box Secret
			}
			v, err := version(ref)
			if err != nil {
				return nil, err
			}
			if v != "" {
				if versions == nil {
					versions = map[string]string{}
				}
				versions[ref] = v
			}
		}
		c.Workloads[i].Spec.SecretVersions = versions
	}
	return &c, nil
}

// Refresh is the outcome of RefreshBox.
type Refresh struct {
	// Rollout is the operation rolling out the new contents; nil when the
	// recorded revision already has them (or Busy).
	Rollout *ApplyResult
	// Busy means another operation of the Box is in progress: the
	// controller refreshes the Box once it ends.
	Busy bool
}

// RefreshBox re-applies a Box whose workloads' Configs or Secrets changed
// since its revision was recorded, as a new revision. Nothing happens if
// none did, or if the Box does not exist.
func (m *Master) RefreshBox(box, caller string) (Refresh, error) {
	rec, err := m.GetBox(box)
	if errors.Is(err, store.ErrNotFound) {
		return Refresh{}, m.clearRefresh(box)
	}
	if err != nil {
		return Refresh{}, err
	}
	nb, err := m.resolveRefs(&rec.Bundle, nil)
	if err != nil {
		return Refresh{}, err
	}
	if sum, _, err := digest(nb); err != nil {
		return Refresh{}, err
	} else if sum == rec.Digest {
		return Refresh{}, m.clearRefresh(box)
	}
	res, err := m.applyBox(&rec.Bundle, "", caller, false, origin{action: ActionChange})
	if errors.Is(err, operation.ErrTargetBusy) {
		if _, err := m.KV.Put(refreshPrefix+box, []byte(caller), 0); err != nil && !errors.Is(err, store.ErrConflict) {
			return Refresh{}, err
		}
		return Refresh{Busy: true}, nil
	}
	if err != nil {
		return Refresh{}, err
	}
	return Refresh{Rollout: &res}, m.clearRefresh(box)
}

func (m *Master) clearRefresh(box string) error {
	if err := m.KV.Delete(refreshPrefix+box, 0); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return nil
}

// refreshPending refreshes the Boxes whose Config or Secret changed while
// another of their operations was in progress, once it has ended.
func (m *Master) refreshPending(time.Time) error {
	items, err := m.KV.List(refreshPrefix)
	if err != nil || len(items) == 0 {
		return err
	}
	ops, err := m.Operations.List()
	if err != nil {
		return err
	}
	busy := map[string]bool{}
	for _, op := range ops {
		if !op.Phase.Terminal() {
			busy[op.Target] = true
		}
	}
	boxes := make([]string, 0, len(items))
	for key := range items {
		boxes = append(boxes, strings.TrimPrefix(key, refreshPrefix))
	}
	sort.Strings(boxes)
	var errs []error
	for _, box := range boxes {
		if busy[boxTarget(box)] {
			continue
		}
		_, err := m.RefreshBox(box, RefreshCaller)
		if errors.Is(err, manifest.ErrInvalid) {
			// e.g. a Config change that no longer fits: the next apply
			// reports it to its deployer.
			err = errors.Join(err, m.clearRefresh(box))
		}
		if err != nil {
			errs = append(errs, fmt.Errorf("refresh box %s: %w", box, err))
		}
	}
	return errors.Join(errs...)
}

// secretUsers returns the workloads of b that use Secret name.
func secretUsers(b *manifest.Bundle, name string) []string {
	users := map[string]bool{}
	for _, w := range b.Workloads {
		for _, s := range w.Spec.Secrets {
			users[w.Name] = users[w.Name] || s.Ref == name
		}
		for _, s := range w.Spec.SecretEnvFrom {
			users[w.Name] = users[w.Name] || s.Ref == name
		}
	}
	var out []string
	for _, w := range slices.Sorted(maps.Keys(users)) {
		if users[w] {
			out = append(out, w)
		}
	}
	return out
}

// SecretUsers returns the workloads of the Box that use Secret name.
func (m *Master) SecretUsers(box, name string) []string {
	rec, err := m.GetBox(box)
	if err != nil {
		return nil
	}
	return secretUsers(&rec.Bundle, name)
}
