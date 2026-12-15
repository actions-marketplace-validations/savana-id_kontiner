package sdk

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/url"
	"sort"
	"strconv"
)

// EnvVar is one environment variable of a workload.
type EnvVar struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

// PatchOptions tune PatchWorkload.
type PatchOptions struct {
	// IfRevision, when not 0, makes the change only if the Box's desired
	// revision is still this one; otherwise it fails with ErrPrecondition
	// and changes nothing (someone else changed the Box in between).
	IfRevision int64
	// IdempotencyKey as for Apply. Empty: a random key reused for retries.
	IdempotencyKey string
}

// PatchWorkload changes one workload of a Box with a JSON merge patch
// (RFC 7386) on its spec: the fields given replace the current ones, a nil
// value removes one, lists replace whole. It records a new Box revision
// and returns at once with the operation rolling it out; follow it with
// WaitOperation.
//
// A change to anything an instance runs (image, env, files, user,
// resources, volumes, readiness, init) replaces the instances gradually,
// following the workload's rollout policy (by default one extra instance at
// a time, never fewer ready than replicas). A change of replicas only starts
// or stops instances; the others keep running. A patch that changes nothing
// returns Changed false and restarts nothing.
//
// patch is a map or struct marshalled to a JSON object, or json.RawMessage.
func (c *Client) PatchWorkload(ctx context.Context, box, workload string, patch any, o PatchOptions) (*Result, error) {
	body, err := json.Marshal(patch)
	if err != nil {
		return nil, fmt.Errorf("sdk: encode patch: %w", err)
	}
	key := o.IdempotencyKey
	if key == "" {
		key = NewIdempotencyKey()
	}
	if len(key) > 128 {
		return nil, fmt.Errorf("sdk: idempotency key longer than 128 characters")
	}
	h := http.Header{"Content-Type": {"application/merge-patch+json"}, "Idempotency-Key": {key}}
	if o.IfRevision != 0 {
		h.Set("If-Match", strconv.FormatInt(o.IfRevision, 10))
	}
	var r Result
	path := "/api/" + APIVersion + "/boxes/" + url.PathEscape(box) + "/workloads/" + url.PathEscape(workload)
	if err := c.do(ctx, http.MethodPatch, path, h, body, &r); err != nil {
		return nil, err
	}
	r.IdempotencyKey = key
	return &r, nil
}

// SetEnv sets a workload's environment variables, keeping the others: a
// name already set gets the new value, a new name is added. Instances are
// replaced gradually when anything changed.
func (c *Client) SetEnv(ctx context.Context, box, workload string, vars map[string]string, o PatchOptions) (*Result, error) {
	return c.editEnv(ctx, box, workload, o, func(env []EnvVar) []EnvVar {
		for i := range env {
			if v, ok := vars[env[i].Name]; ok {
				env[i].Value = v
			}
		}
		for _, name := range sortedKeys(vars) {
			if !hasEnv(env, name) {
				env = append(env, EnvVar{name, vars[name]})
			}
		}
		return env
	})
}

// UnsetEnv removes environment variables from a workload.
func (c *Client) UnsetEnv(ctx context.Context, box, workload string, names []string, o PatchOptions) (*Result, error) {
	drop := map[string]bool{}
	for _, n := range names {
		drop[n] = true
	}
	return c.editEnv(ctx, box, workload, o, func(env []EnvVar) []EnvVar {
		out := env[:0]
		for _, e := range env {
			if !drop[e.Name] {
				out = append(out, e)
			}
		}
		return out
	})
}

// SetImage changes a workload's image; its instances are replaced gradually.
func (c *Client) SetImage(ctx context.Context, box, workload, image string, o PatchOptions) (*Result, error) {
	return c.PatchWorkload(ctx, box, workload, map[string]any{"image": image}, o)
}

// Scale sets a workload's replicas: instances are started or stopped, and
// the running ones are not restarted.
func (c *Client) Scale(ctx context.Context, box, workload string, replicas int, o PatchOptions) (*Result, error) {
	return c.PatchWorkload(ctx, box, workload, map[string]any{"replicas": replicas}, o)
}

// editEnv reads the workload's env, edits it, and patches it back guarded by
// the revision it read (unless the caller gave one), so a concurrent change
// is not lost: that fails with ErrPrecondition and the caller may retry.
func (c *Client) editEnv(ctx context.Context, box, workload string, o PatchOptions, edit func([]EnvVar) []EnvVar) (*Result, error) {
	b, err := c.GetBox(ctx, box)
	if err != nil {
		return nil, err
	}
	var wl *Workload
	for i := range b.Workloads {
		if b.Workloads[i].Name == workload {
			wl = &b.Workloads[i]
		}
	}
	if wl == nil {
		return nil, &APIError{Status: http.StatusNotFound, Code: "not_found", Message: fmt.Sprintf("box %s has no workload %s", box, workload)}
	}
	if o.IfRevision == 0 {
		o.IfRevision = b.Revision
	}
	env := edit(append([]EnvVar(nil), wl.Env...))
	var v any = env
	if len(env) == 0 {
		v = nil // remove the field
	}
	return c.PatchWorkload(ctx, box, workload, map[string]any{"env": v}, o)
}

func hasEnv(env []EnvVar, name string) bool {
	for _, e := range env {
		if e.Name == name {
			return true
		}
	}
	return false
}

func sortedKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}
