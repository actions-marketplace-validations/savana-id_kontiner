// Package standalone runs workloads on a worker without a master. Box
// manifests dropped into a directory are the desired state; the controller
// keeps each workload at its replica count on the worker's executor,
// replaces failed instances with backoff, rolls a changed spec by stopping
// the old instances before starting new ones (safe for single-writer
// volumes), and stops workloads whose manifest was removed.
package standalone

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/savana-id/kontiner/internal/agent"
	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/quantity"
)

// Backoff bounds for replacing failed instances of one workload.
const (
	MinBackoff = time.Second
	MaxBackoff = time.Minute
)

// Controller reconciles manifests in Dir onto Exec.
type Controller struct {
	Dir      string
	Exec     agent.Executor
	Node     string
	Interval time.Duration // default 2s
	Log      io.Writer
	// Name prefixes log lines (default "standalone").
	Name string
	Now  func() time.Time

	files     map[string]fileState // manifest path -> last valid content
	workloads map[string]*workload // "box/workload" -> state
	owned     map[string]string    // instance -> "box/workload"
	lastPhase map[string]instance.Phase
}

type fileState struct {
	mod    time.Time
	size   int64
	bundle *manifest.Bundle
	err    string
}

type workload struct {
	box      string
	spec     manifest.Named[manifest.WorkloadSpec]
	digest   string
	failures int
	retryAt  time.Time
}

func (c *Controller) now() time.Time {
	if c.Now != nil {
		return c.Now()
	}
	return time.Now()
}

func (c *Controller) logf(format string, args ...any) {
	if c.Log != nil {
		name := c.Name
		if name == "" {
			name = "standalone"
		}
		fmt.Fprintf(c.Log, name+": "+format+"\n", args...)
	}
}

// Run reconciles every Interval until ctx is cancelled, then stops every
// instance it started.
func (c *Controller) Run(ctx context.Context) error {
	if c.Interval <= 0 {
		c.Interval = 2 * time.Second
	}
	if err := os.MkdirAll(c.Dir, 0o700); err != nil {
		return err
	}
	c.logf("watching %s for Box manifests (*.yaml, *.yml)", c.Dir)
	t := time.NewTicker(c.Interval)
	defer t.Stop()
	for {
		c.Reconcile(ctx)
		select {
		case <-ctx.Done():
			return nil
		case <-t.C:
		}
	}
}

// desired loads the manifests, keeping the last valid content of a file
// that became invalid.
func (c *Controller) desired() map[string]manifest.Named[manifest.WorkloadSpec] {
	if c.files == nil {
		c.files = map[string]fileState{}
	}
	paths, _ := filepath.Glob(filepath.Join(c.Dir, "*.yaml"))
	more, _ := filepath.Glob(filepath.Join(c.Dir, "*.yml"))
	paths = append(paths, more...)
	sort.Strings(paths)
	seen := map[string]bool{}
	for _, p := range paths {
		seen[p] = true
		fi, err := os.Stat(p)
		if err != nil {
			continue
		}
		old, known := c.files[p]
		if known && old.mod.Equal(fi.ModTime()) && old.size == fi.Size() {
			continue
		}
		st := fileState{mod: fi.ModTime(), size: fi.Size(), bundle: old.bundle}
		f, err := os.Open(p)
		if err == nil {
			var b *manifest.Bundle
			b, err = manifest.Parse(f)
			f.Close()
			if err == nil {
				st.bundle = b
				if len(b.Services) > 0 || len(b.Ingresses) > 0 {
					c.logf("%s: Services and Ingresses need a master; ignored in standalone mode", filepath.Base(p))
				}
				c.logf("%s: loaded Box %s (%d workload(s))", filepath.Base(p), b.Box, len(b.Workloads))
			}
		}
		if err != nil {
			st.err = err.Error()
			if st.bundle != nil {
				c.logf("%s: invalid, keeping the previous version: %v", filepath.Base(p), err)
			} else {
				c.logf("%s: invalid: %v", filepath.Base(p), err)
			}
		}
		c.files[p] = st
	}
	for p := range c.files {
		if !seen[p] {
			c.logf("%s: removed", filepath.Base(p))
			delete(c.files, p)
		}
	}
	out := map[string]manifest.Named[manifest.WorkloadSpec]{}
	owner := map[string]string{}
	for _, p := range sortedKeys(c.files) {
		b := c.files[p].bundle
		if b == nil {
			continue
		}
		if prev, dup := owner[b.Box]; dup {
			c.logf("%s: Box %s is already defined in %s; ignored", filepath.Base(p), b.Box, filepath.Base(prev))
			continue
		}
		owner[b.Box] = p
		for _, w := range b.Workloads {
			out[b.Box+"/"+w.Name] = w
		}
	}
	return out
}

func sortedKeys[V any](m map[string]V) []string {
	keys := make([]string, 0, len(m))
	for k := range m {
		keys = append(keys, k)
	}
	sort.Strings(keys)
	return keys
}

// specDigest identifies what an instance runs; the replica count is not
// part of it, so scaling does not replace running instances.
func specDigest(s manifest.WorkloadSpec) string {
	s.Replicas = 0
	b, _ := json.Marshal(s)
	sum := sha256.Sum256(b)
	return hex.EncodeToString(sum[:8])
}

// Reconcile performs one pass.
func (c *Controller) Reconcile(ctx context.Context) {
	if c.workloads == nil {
		c.workloads = map[string]*workload{}
		c.owned = map[string]string{}
		c.lastPhase = map[string]instance.Phase{}
	}
	now := c.now()
	want := c.desired()

	statuses := map[string]agent.ExecStatus{}
	for _, st := range c.Exec.Instances() {
		statuses[st.InstanceID] = st
		if st.Phase != c.lastPhase[st.InstanceID] {
			msg := string(st.Phase)
			if st.Reason != "" {
				msg += ": " + st.Reason
			}
			c.logf("%s %s", st.InstanceID, msg)
			c.lastPhase[st.InstanceID] = st.Phase
		}
	}

	// Instances this controller did not start (left from before a restart,
	// reported Failed by the executor's recovery): stop and forget them.
	for id, st := range statuses {
		if _, ok := c.owned[id]; ok {
			continue
		}
		c.retire(ctx, id, st)
	}

	// Keep driving retired instances until they are stopped and forgotten.
	for _, id := range sortedKeys(c.owned) {
		if strings.HasPrefix(c.owned[id], "retired:") {
			c.retire(ctx, id, statuses[id])
		}
	}

	// Workloads that are gone, or whose spec changed: retire old instances.
	byKey := map[string][]string{}
	for id, key := range c.owned {
		byKey[key] = append(byKey[key], id)
	}
	for key, w := range c.workloads {
		spec, ok := want[key]
		if ok && specDigest(spec.Spec) == w.digest {
			continue
		}
		if !ok {
			c.logf("%s: removed; stopping %d instance(s)", key, len(byKey[key]))
		} else {
			c.logf("%s: spec changed; replacing instances", key)
		}
		for _, id := range byKey[key] {
			c.retire(ctx, id, statuses[id])
		}
		delete(c.workloads, key)
	}

	for _, key := range sortedKeys(want) {
		spec := want[key]
		w := c.workloads[key]
		if w != nil {
			w.spec = spec // e.g. a new replica count
		}
		if w == nil {
			// A new or changed workload starts only once its previous
			// instances are gone: they may hold its volumes.
			if pending := c.retiring(key); pending > 0 {
				continue
			}
			box, _, _ := strings.Cut(key, "/")
			w = &workload{box: box, spec: spec, digest: specDigest(spec.Spec)}
			c.workloads[key] = w
		}
		c.converge(ctx, key, w, statuses, now)
	}
}

// retiring counts instances of key (old spec, removed, or failed) that
// have not yet been stopped and forgotten.
func (c *Controller) retiring(key string) int {
	n := 0
	for _, k := range c.owned {
		if k == retiredKey(key) {
			n++
		}
	}
	return n
}

func retiredKey(key string) string { return "retired:" + key }

// retire stops an instance and forgets it once it is terminal with its
// volumes released.
func (c *Controller) retire(ctx context.Context, id string, st agent.ExecStatus) {
	if key, ok := c.owned[id]; ok && !strings.HasPrefix(key, "retired:") {
		c.owned[id] = retiredKey(key)
	}
	if st.InstanceID == "" {
		// The executor no longer knows it.
		delete(c.owned, id)
		delete(c.lastPhase, id)
		return
	}
	if st.Phase.Terminal() && st.VolumesUnmounted {
		c.Exec.Forget(id)
		delete(c.owned, id)
		delete(c.lastPhase, id)
		return
	}
	if err := c.Exec.Stop(ctx, id); err != nil {
		c.logf("stop %s: %v", id, err)
	}
}

// converge keeps one workload at its replica count.
func (c *Controller) converge(ctx context.Context, key string, w *workload, statuses map[string]agent.ExecStatus, now time.Time) {
	var live []string
	for id, k := range c.owned {
		if k != key {
			continue
		}
		st := statuses[id]
		switch {
		case st.InstanceID == "":
			delete(c.owned, id) // forgotten elsewhere
		case st.Phase.Terminal():
			// Not restarted in place: replace it, with backoff.
			w.failures++
			d := MinBackoff << min(w.failures-1, 6)
			if d > MaxBackoff {
				d = MaxBackoff
			}
			w.retryAt = now.Add(d)
			c.logf("%s: instance %s ended (%s); replacing in %s", key, id, describe(st), d)
			c.owned[id] = retiredKey(key)
			c.retire(ctx, id, st)
		default:
			if st.Ready {
				w.failures = 0
			}
			live = append(live, id)
		}
	}
	sort.Strings(live)
	replicas := w.spec.Spec.Replicas
	for len(live) > replicas {
		id := live[len(live)-1]
		live = live[:len(live)-1]
		c.logf("%s: scaling down, stopping %s", key, id)
		c.retire(ctx, id, statuses[id])
	}
	if len(live) >= replicas || now.Before(w.retryAt) {
		return
	}
	if len(w.spec.Spec.Volumes) > 0 && c.retiring(key) > 0 {
		return // single writer: the ended instance must release its volumes first
	}
	res, err := resources(w.spec.Spec)
	if err != nil {
		c.logf("%s: %v", key, err)
		return
	}
	for i := len(live); i < replicas; i++ {
		id := newInstanceID(w.box, w.spec.Name)
		a := master.Assignment{
			Assignment: cluster.Assignment{WorkloadID: key, InstanceID: id, Revision: w.digest, Node: c.Node, Resources: res},
			Box:        w.box, Workload: w.spec.Name, Image: w.spec.Spec.Image, Spec: w.spec.Spec,
			CreatedAt: now,
		}
		for _, v := range w.spec.Spec.Volumes {
			a.Volumes = append(a.Volumes, v.Name)
		}
		if err := c.Exec.Start(ctx, a); err != nil {
			c.logf("%s: start %s: %v", key, id, err)
			continue
		}
		c.owned[id] = key
		c.logf("%s: started %s", key, id)
	}
}

func describe(st agent.ExecStatus) string {
	if st.Reason != "" {
		return string(st.Phase) + ": " + st.Reason
	}
	return string(st.Phase)
}

func resources(s manifest.WorkloadSpec) (cluster.Resources, error) {
	var r cluster.Resources
	var err error
	if s.Resources.Requests.CPU != "" {
		if r.CPUMillis, err = quantity.ParseCPUMillis(s.Resources.Requests.CPU); err != nil {
			return r, fmt.Errorf("cpu request: %w", err)
		}
	}
	if s.Resources.Requests.Memory != "" {
		if r.MemBytes, err = quantity.ParseMemoryBytes(s.Resources.Requests.Memory); err != nil {
			return r, fmt.Errorf("memory request: %w", err)
		}
	}
	return r, nil
}

func newInstanceID(box, workload string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return fmt.Sprintf("%s-%s-%s", box, workload, hex.EncodeToString(b))
}
