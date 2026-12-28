package master

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/scheduler"
	"github.com/savana-id/kontiner/internal/store"
	"github.com/savana-id/kontiner/sdk"
)

// ErrStaleDrain means that a drain would no longer do what its preview showed.
var ErrStaleDrain = errors.New("a drain of this node would no longer do what the preview showed")

// ErrDrainBusy means that Boxes on the node are changing, so what a drain
// would do to them cannot be told.
var ErrDrainBusy = errors.New("operations are in progress for Boxes on this node")

// PreviewDrain returns what DrainNode would do now, without changing anything.
//
// It runs the rollout itself (convergeWorkload, and so the scheduler) for
// every Box on the node, on a copy of the assignments and nodes that is kept
// in memory. New instances become ready there and stopped ones stop at once.
// So the rules are those of a drain, but not its timing: when several Boxes
// want the last free capacity, another one may get it.
func (m *Master) PreviewDrain(name string, now time.Time) (sdk.DrainPreview, error) {
	s, err := m.newDrainSim(name, now)
	if err != nil {
		return sdk.DrainPreview{}, err
	}
	if err := s.run(); err != nil {
		return sdk.DrainPreview{}, err
	}
	return s.result()
}

// DrainNodeAt is DrainNode if the drain would still do what the preview with
// this version showed; else it is ErrStaleDrain, or ErrDrainBusy, and nothing
// changes.
func (m *Master) DrainNodeAt(name, version, caller string, now time.Time) (DrainStatus, error) {
	if err := m.setDrainAt(name, version, now); err != nil {
		return DrainStatus{}, err
	}
	return m.startDrain(name, caller)
}

// setDrainAt holds the placement lock from the check until the node is marked.
// Whatever else decides what a drain does is written under that lock too:
// placements, the current revision of a Box, and whether a node takes
// instances. So a change either counts in the check, or comes after the drain
// has started and meets a draining node, like any later one.
func (m *Master) setDrainAt(name, version string, now time.Time) error {
	m.sched.Lock()
	defer m.sched.Unlock()
	p, err := m.PreviewDrain(name, now)
	if err != nil {
		return err
	}
	if len(p.Busy) > 0 {
		return fmt.Errorf("%w: %s", ErrDrainBusy, strings.Join(p.Busy, ", "))
	}
	if p.Version != version {
		return ErrStaleDrain
	}
	if drainHook != nil {
		drainHook() // tests: widen the gap between the check and the mark
	}
	_, err = m.Nodes.SetDrain(name, true)
	return err
}

// drainHook, when set by a test, runs between the check of a drain and its
// start.
var drainHook func()

// simKV keeps the assignments and nodes, and every write, in memory. The rest
// is read from the real store, which it never writes to.
type simKV struct {
	*store.MemKV
	base store.KV
}

func simOwn(key string) bool {
	return strings.HasPrefix(key, "assign/") || strings.HasPrefix(key, "nodes/")
}

func (k simKV) Get(key string) (store.Item, error) {
	it, err := k.MemKV.Get(key)
	if errors.Is(err, store.ErrNotFound) && !simOwn(key) {
		return k.base.Get(key)
	}
	return it, err
}

func (k simKV) Put(key string, value []byte, rev int64) (int64, error) {
	if _, err := k.MemKV.Get(key); err != nil && !simOwn(key) {
		rev = -1 // rev is of the real store
	}
	return k.MemKV.Put(key, value, rev)
}

func (k simKV) List(prefix string) (map[string]store.Item, error) {
	own, err := k.MemKV.List(prefix)
	if err != nil || simOwn(prefix) {
		return own, err
	}
	all, err := k.base.List(prefix)
	if err != nil {
		return nil, err
	}
	for key, it := range own {
		all[key] = it
	}
	return all, nil
}

type drainSim struct {
	real, m *Master // m works on the copy
	node    cluster.Node
	now     time.Time
	before  map[string]Assignment // the real assignments
	start   []cluster.Node        // with what is allocated before the drain
	boxes   []*simBox
	busy    []string
	notes   []string
}

type simBox struct {
	rec     BoxRecord
	proven  bool
	failure string // its operation would end here
	reason  map[string]string
	min     map[string]int // the fewest ready instances, by workload
}

func (m *Master) newDrainSim(name string, now time.Time) (*drainSim, error) {
	node, err := m.Nodes.Get(name)
	if err != nil {
		return nil, err
	}
	all, _, err := m.assignments()
	if err != nil {
		return nil, err
	}
	list, err := m.Nodes.List()
	if err != nil {
		return nil, err
	}
	kv := simKV{MemKV: store.NewMemKV(), base: m.KV}
	s := &drainSim{real: m, node: node, now: now, before: all, start: withAllocations(list, all),
		m: &Master{KV: kv, Nodes: cluster.NewNodeRegistry(kv), Version: m.Version}}
	for _, n := range list {
		if n.Name == name {
			n.Draining = true
		}
		if err := s.m.Nodes.Register(n); err != nil {
			return nil, err
		}
	}
	// The same Boxes as in reconvergeNode.
	names := map[string]bool{}
	for _, a := range all {
		if a.Node == name && a.Box != "" && a.Job == "" {
			names[a.Box] = true
		}
	}
	// Of everything else only the capacity that it takes matters.
	rest := map[string]cluster.Resources{}
	for _, a := range all {
		if names[a.Box] && a.Job == "" {
			if err := s.m.putAssignment(a, 0); err != nil {
				return nil, err
			}
		} else if !endedRun(a) {
			r := rest[a.Node]
			r.CPUMillis += a.Resources.CPUMillis
			r.MemBytes += a.Resources.MemBytes
			rest[a.Node] = r
		}
	}
	for n, r := range rest {
		if err := s.m.putAssignment(Assignment{Assignment: cluster.Assignment{InstanceID: "rest/" + n, Node: n, Resources: r}}, 0); err != nil {
			return nil, err
		}
	}
	if ok, why := node.Live(now, HeartbeatGrace); !ok {
		s.notes = append(s.notes, "node "+name+" does not answer ("+why+"): it cannot confirm that instances stopped")
	}
	for _, box := range sortedKeys(names) {
		if err := s.addBox(box); err != nil {
			return nil, err
		}
	}
	return s, nil
}

func sortedKeys[V any](set map[string]V) []string {
	out := make([]string, 0, len(set))
	for k := range set {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// addBox prepares the Box as the apply of a drain would record it.
func (s *drainSim) addBox(name string) error {
	if _, active, err := s.real.Operations.Active(boxTarget(name)); err != nil {
		return err
	} else if active {
		s.busy = append(s.busy, name)
	}
	b := &simBox{rec: BoxRecord{Name: name}, reason: map[string]string{}, min: map[string]int{}}
	s.boxes = append(s.boxes, b)
	rec, err := s.real.GetBox(name)
	if errors.Is(err, store.ErrNotFound) {
		b.failure = "the Box is being deleted"
		return nil
	}
	if err != nil {
		return err
	}
	b.rec = rec
	bundle, err := s.real.resolveRefs(&rec.Bundle, nil)
	if err == nil {
		err = s.real.CheckObjects(bundle)
	}
	var next nextState
	if err == nil {
		next, err = s.real.nextState(rec, bundle, true)
	}
	if errors.Is(err, manifest.ErrInvalid) {
		b.failure = "the Box cannot be applied again: " + err.Error()
		return nil
	}
	if err != nil {
		return err
	}
	st, err := s.real.BoxState(name)
	if err != nil {
		return err
	}
	b.rec.Bundle = *next.bundle
	b.proven = !next.changed && st.LastSucceededRevision == rec.Revision
	switch {
	case next.changed:
		s.notes = append(s.notes, fmt.Sprintf("box %s: a drain also rolls out changes that are not applied yet, as revision %d", name, rec.Revision+1))
	case !b.proven:
		s.notes = append(s.notes, fmt.Sprintf("box %s: revision %d was never rolled out successfully; a drain tries it again and may fail", name, rec.Revision))
	}
	return nil
}

// run takes steps until none changes anything.
func (s *drainSim) run() error {
	if err := s.countReady(); err != nil {
		return err
	}
	// Each step that changes something starts or stops an instance.
	for left := 100 + 10*len(s.before); left > 0; left-- {
		from, _ := s.m.changes.current()
		for _, b := range s.boxes {
			if b.failure == "" {
				if err := s.step(b); err != nil {
					return err
				}
			}
		}
		if err := s.countReady(); err != nil {
			return err
		}
		if to, _ := s.m.changes.current(); to == from {
			return nil
		}
		if err := s.workers(); err != nil {
			return err
		}
	}
	return fmt.Errorf("preview of the drain of %s does not come to an end", s.node.Name)
}

// step is converge for the Box's workloads.
func (s *drainSim) step(b *simBox) error {
	all, revs, err := s.m.assignments()
	if err != nil {
		return err
	}
	nodes, list, err := s.m.nodeMap()
	if err != nil {
		return err
	}
	for id, a := range all {
		if a.Box == b.rec.Name && !slices.ContainsFunc(b.rec.Bundle.Workloads, func(w manifest.Named[manifest.WorkloadSpec]) bool { return w.Name == a.Workload }) {
			if err := s.m.stop(a, revs[id]); err != nil {
				return err
			}
		}
	}
	for _, w := range b.rec.Bundle.Workloads {
		mem, failure, _, err := s.m.convergeWorkload(b.rec, w, b.proven, all, revs, nodes, list, s.now)
		if err != nil {
			return err
		}
		b.reason[w.Name] = mem.Reason
		if failure != "" {
			b.reason[w.Name] = failure
			b.failure = "Workload/" + w.Name + ": " + failure
		}
	}
	return nil
}

// workers does what the agents of the nodes would: what was placed becomes
// ready, and what must stop does, but not on a node that does not answer.
func (s *drainSim) workers() error {
	all, revs, err := s.m.assignments()
	if err != nil {
		return err
	}
	nodes, _, err := s.m.nodeMap()
	if err != nil {
		return err
	}
	for id, a := range all {
		n := nodes[a.Node]
		live, _ := n.Live(s.now, HeartbeatGrace)
		_, old := s.before[id]
		if a.Box == "" || !live || n.Fenced || (old && !a.Stop) || (!old && a.Status != nil && !a.Stop) {
			continue
		}
		a.Status = &InstanceStatus{InstanceID: id, PlacementGeneration: a.PlacementGeneration, FenceEpoch: n.FenceEpoch, Phase: instance.PhaseReady, Ready: true}
		if a.Stop {
			a.Status.Phase, a.Status.Ready, a.Status.VolumesUnmounted = instance.PhaseStopped, false, true
		}
		if err := s.m.writeAssignment(a, revs[id]); err != nil {
			return err
		}
	}
	return s.m.collect()
}

// readyNow counts the ready instances that keep running, by workload.
func readyNow(all map[string]Assignment, nodes map[string]cluster.Node) map[string]int {
	out := map[string]int{}
	for _, a := range all {
		if a.Job == "" && !a.Stop && ready(a, nodes) {
			out[a.Box+"/"+a.Workload]++
		}
	}
	return out
}

func (s *drainSim) countReady() error {
	all, _, err := s.m.assignments()
	if err != nil {
		return err
	}
	nodes, _, err := s.m.nodeMap()
	if err != nil {
		return err
	}
	n := readyNow(all, nodes)
	for _, b := range s.boxes {
		for _, w := range s.workloads(b) {
			if old, ok := b.min[w]; !ok || n[b.rec.Name+"/"+w] < old {
				b.min[w] = n[b.rec.Name+"/"+w]
			}
		}
	}
	return nil
}

// workloads are those of the Box that has instances now or should have some.
func (s *drainSim) workloads(b *simBox) []string {
	names := map[string]bool{}
	for _, w := range b.rec.Bundle.Workloads {
		names[w.Name] = true
	}
	for _, a := range s.before {
		if a.Box == b.rec.Name && a.Job == "" {
			names[a.Workload] = true
		}
	}
	return sortedKeys(names)
}

func (s *drainSim) result() (sdk.DrainPreview, error) {
	after, _, err := s.m.assignments()
	if err != nil {
		return sdk.DrainPreview{}, err
	}
	nodes, list, err := s.m.nodeMap()
	if err != nil {
		return sdk.DrainPreview{}, err
	}
	realNodes := map[string]cluster.Node{}
	for _, n := range s.start {
		realNodes[n.Name] = n
	}
	readyBefore, readyAfter := readyNow(s.before, realNodes), readyNow(after, nodes)
	p := sdk.DrainPreview{Node: s.node.Name, Draining: s.node.Draining, Busy: s.busy, Warnings: s.notes, Workloads: []sdk.DrainWorkload{}, Nodes: []sdk.DrainTarget{}}
	for _, b := range s.boxes {
		for _, name := range s.workloads(b) {
			if w, ok := s.workload(b, name, after); ok {
				key := b.rec.Name + "/" + name
				w.Ready, w.MinReady, w.ReadyAfter = readyBefore[key], b.min[name], readyAfter[key]
				w.Downtime = w.Ready > 0 && w.MinReady == 0
				p.Workloads = append(p.Workloads, w)
			}
		}
	}
	p.Workloads = append(p.Workloads, s.runs()...)
	for i, n := range withAllocations(list, after) {
		if n.Name == s.node.Name {
			continue
		}
		t := sdk.DrainTarget{Name: n.Name, Allocatable: sdk.Resources(n.Allocatable), Allocated: sdk.Resources(s.start[i].Allocated), AllocatedAfter: sdk.Resources(n.Allocated)}
		if ok, why := scheduler.Fit(n, scheduler.Request{SystemOnly: n.SystemWorker, Now: s.now, HeartbeatGrace: HeartbeatGrace}); !ok {
			t.Unavailable = why
		}
		p.Nodes = append(p.Nodes, t)
	}
	p.Version, err = s.version(p)
	return p, err
}

// workload is what happens to one workload; ok is false when that is nothing.
func (s *drainSim) workload(b *simBox, name string, after map[string]Assignment) (w sdk.DrainWorkload, ok bool) {
	w = sdk.DrainWorkload{Box: b.rec.Name, Workload: name, Revision: b.rec.Revision, Instances: []sdk.DrainInstance{}}
	for _, x := range b.rec.Bundle.Workloads {
		if x.Name == name {
			w.Replicas = x.Spec.Replicas
		}
	}
	placed := 0
	for id, a := range after {
		if _, old := s.before[id]; !old && a.Box == b.rec.Name && a.Workload == name && !a.Stop {
			w.Targets = append(w.Targets, a.Node)
			placed++
		}
	}
	sort.Strings(w.Targets)
	stays := false
	for _, id := range sortedKeys(s.before) {
		a := s.before[id]
		if a.Box != b.rec.Name || a.Workload != name || a.Job != "" || a.Stop {
			continue
		}
		here := a.Node == s.node.Name
		if x, left := after[id]; left && !x.Stop {
			if here {
				reason := BlockedByVolumes
				if len(a.Volumes) == 0 {
					stays = true
					if reason = b.failure; reason == "" {
						reason = b.reason[name]
					}
				}
				w.Instances = append(w.Instances, sdk.DrainInstance{ID: id, Node: a.Node, Outcome: sdk.DrainStays, Reason: reason})
			}
			continue
		}
		i := sdk.DrainInstance{ID: id, Node: a.Node, Outcome: sdk.DrainMoves}
		if placed--; placed < 0 {
			i.Outcome, i.Reason = sdk.DrainStops, "no replacement: "+b.reason[name]
			if w.Replicas == 0 {
				i.Reason = "the Box has no such workload, or no replicas of it"
			}
		}
		w.Instances = append(w.Instances, i)
	}
	if stays || b.failure != "" {
		if w.Reason = b.failure; w.Reason == "" {
			w.Reason = b.reason[name]
		}
	}
	return w, len(w.Instances) > 0 || len(w.Targets) > 0
}

// runs are the CronJob runs on the node. A drain lets them finish.
func (s *drainSim) runs() []sdk.DrainWorkload {
	byJob := map[string]*sdk.DrainWorkload{}
	for _, id := range sortedKeys(s.before) {
		a := s.before[id]
		if a.Node != s.node.Name || a.Job == "" || a.Stop {
			continue
		}
		key := a.Box + "/" + a.Job
		if byJob[key] == nil {
			byJob[key] = &sdk.DrainWorkload{Box: a.Box, Workload: a.Job, CronJob: true, Revision: a.RevisionNum}
		}
		byJob[key].Instances = append(byJob[key].Instances, sdk.DrainInstance{ID: id, Node: a.Node, Outcome: sdk.DrainFinishes})
	}
	var out []sdk.DrainWorkload
	for _, key := range sortedKeys(byJob) {
		out = append(out, *byJob[key])
	}
	return out
}

// version identifies what the preview promises: which instances move, stop, or
// stay, at which revisions, and how many stay ready. It leaves out what may
// change without breaking that: reasons, free capacity, and the nodes that
// replacements are expected on.
func (s *drainSim) version(p sdk.DrainPreview) (string, error) {
	live, _ := s.node.Live(s.now, HeartbeatGrace)
	workloads := slices.Clone(p.Workloads)
	for i, w := range workloads {
		workloads[i].Targets, workloads[i].Reason = nil, ""
		workloads[i].Instances = slices.Clone(w.Instances)
		for j := range w.Instances {
			workloads[i].Instances[j].Reason = ""
		}
	}
	raw, err := json.Marshal(struct {
		Node             string
		Draining, Fenced bool
		FenceEpoch       uint64
		Live             bool
		Boxes            []string // e.g. a Config that changed since
		Busy             []string
		Workloads        []sdk.DrainWorkload
	}{s.node.Name, s.node.Draining, s.node.Fenced, s.node.FenceEpoch, live, s.digests(), p.Busy, workloads})
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(raw)
	return hex.EncodeToString(sum[:16]), nil
}

func (s *drainSim) digests() []string {
	var out []string
	for _, b := range s.boxes {
		sum, _, err := digest(&b.rec.Bundle)
		if err != nil {
			sum = err.Error()
		}
		out = append(out, fmt.Sprintf("%s@%d %t %s", b.rec.Name, b.rec.Revision, b.proven, sum))
	}
	return out
}
