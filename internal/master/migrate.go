package master

import (
	"cmp"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/instance"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/operation"
	"github.com/savana-id/kontiner/internal/scheduler"
	"github.com/savana-id/kontiner/internal/store"
	"github.com/savana-id/kontiner/internal/volume"
)

// A migration moves one instance of a workload, with its volumes, to a node
// that an operator chose.
//
// Without volumes: the new instance starts on the target, and the old one
// stops once it is ready. With volumes there is one writer, so there is
// downtime:
//
//	check    both workers look at the volumes, while the instance runs
//	stop     the target's room is reserved; the instance stops and unmounts
//	copy     each volume is sent, and compared at both ends
//	install  the copies become mountable on the target
//	start    the new instance runs on them until it is ready
//	commit   the ownership records switch to the target
//	confirm  the target has the copies on disk; then the source deletes its own
//
// The commit is the point of no return. Before it, a failure or an abort goes
// back: the new instance stops, the source gets its volumes back, which
// nothing has written to, and the instance runs there again. The Box is
// reserved throughout, so nothing else places an instance of it.

// OpMigrate is the operation type of a migration.
const OpMigrate = "migrate-instance"

// ErrNotMigratable means that the instance or the target cannot be used as
// things are now. Nothing was changed.
var ErrNotMigratable = errors.New("cannot migrate")

// ErrMigrationCommitted means that a migration can no longer be aborted.
var ErrMigrationCommitted = errors.New("master: the migration can no longer be aborted: the instance runs on the target")

// MigrationStage is how far a migration is.
type MigrationStage string

const (
	StageCheck   MigrationStage = "check"
	StageStop    MigrationStage = "stop"
	StageCopy    MigrationStage = "copy"
	StageInstall MigrationStage = "install"
	StageStart   MigrationStage = "start"
	StageCommit  MigrationStage = "commit"
	StageConfirm MigrationStage = "confirm"
	StageRetire  MigrationStage = "retire" // without volumes: the old instance stops
	StageUndo    MigrationStage = "undo"
	StageRestart MigrationStage = "restart" // on the source, after undo
	StageDone    MigrationStage = "done"
)

// committed reports whether the stage is past the point of no return.
func (s MigrationStage) committed() bool {
	return s == StageCommit || s == StageConfirm || s == StageRetire
}

// Limits of a migration.
var (
	// MigrationPatience is how long a worker may take over a step without
	// any progress.
	MigrationPatience = 10 * time.Minute
	// MigrationAttempts is how often a volume is sent before giving up.
	MigrationAttempts = 3
	// migrationSpare is free disk to leave on the target, besides a tenth of
	// what the volumes hold.
	migrationSpare int64 = 1 << 30
)

// MigrationVolume is one volume of a migration.
type MigrationVolume struct {
	Name string `json:"name"`
	// SizeBytes is about what it holds, and SentBytes what was sent of it.
	SizeBytes int64 `json:"sizeBytes"`
	SentBytes int64 `json:"sentBytes"`
	// Verified: the copy is the same as the source.
	Verified bool `json:"verified"`

	ID           string    `json:"id,omitempty"`
	CreatedAt    time.Time `json:"createdAt,omitzero"`
	Generation   uint64    `json:"generation,omitempty"` // on the source
	SourceOK     bool      `json:"sourceOK,omitempty"`
	TargetOK     bool      `json:"targetOK,omitempty"`
	SourceDigest string    `json:"sourceDigest,omitempty"`
	TargetDigest string    `json:"targetDigest,omitempty"`
	Installed    bool      `json:"installed,omitempty"`
	Confirmed    bool      `json:"confirmed,omitempty"`
	Released     bool      `json:"released,omitempty"`
}

// Migration is the record of a migration, kept with its operation.
type Migration struct {
	Operation string `json:"operation"`
	Box       string `json:"box"`
	Workload  string `json:"workload"`
	Instance  string `json:"instance"`
	From      string `json:"from"`
	To        string `json:"to"`
	// NewInstance is the instance on the target, and Restarted the one that
	// runs on the source again after a failure.
	NewInstance string            `json:"newInstance,omitempty"`
	Restarted   string            `json:"restarted,omitempty"`
	Stage       MigrationStage    `json:"stage"`
	Volumes     []MigrationVolume `json:"volumes"`
	Attempt     int               `json:"attempt,omitempty"`
	// Failure is why the migration goes back, or went back.
	Failure   string    `json:"failure,omitempty"`
	StartedAt time.Time `json:"startedAt"`

	Source        *Assignment `json:"source,omitempty"`
	SourceStopped bool        `json:"sourceStopped,omitempty"`
	TargetFree    int64       `json:"targetFree,omitempty"`
	Epoch         int64       `json:"epoch,omitempty"`
	// Work grows while a worker is busy; MovedAt is when it last did, or
	// when the stage began.
	Work    int64           `json:"work,omitempty"`
	MovedAt time.Time       `json:"movedAt"`
	Ended   operation.Phase `json:"ended,omitempty"`
	Note    string          `json:"note,omitempty"`
}

// Steps that a worker is told to do for a volume.
const (
	StepCheckSource = "check-source"
	StepCheckTarget = "check-target"
	StepSend        = "send"
	StepReceive     = "receive"
	StepInstall     = "install"
	StepConfirm     = "confirm"
	StepRelease     = "release"
)

// MoveTask is one step for one volume. The worker does it until it is no
// longer listed, and reports with the same Operation, Volume, Step, Attempt.
type MoveTask struct {
	Operation string `json:"operation"`
	Volume    string `json:"volume"`
	Step      string `json:"step"`
	Attempt   int    `json:"attempt"`
	// For install and confirm.
	ID         string    `json:"id,omitempty"`
	CreatedAt  time.Time `json:"createdAt,omitzero"`
	Generation uint64    `json:"generation,omitempty"`
}

// MoveReport is how far a worker is with a task.
type MoveReport struct {
	Operation string `json:"operation"`
	Volume    string `json:"volume"`
	Step      string `json:"step"`
	Attempt   int    `json:"attempt"`
	Done      bool   `json:"done"`
	Error     string `json:"error,omitempty"`
	// Sent is what went over the network. Work is how much was done since
	// the last report: a step that does nothing for long is given up.
	Sent int64 `json:"sent,omitempty"`
	Work int64 `json:"work,omitempty"`
	// Of check-source.
	ID         string    `json:"id,omitempty"`
	CreatedAt  time.Time `json:"createdAt,omitzero"`
	Generation uint64    `json:"generation,omitempty"`
	SizeBytes  int64     `json:"sizeBytes,omitempty"`
	// Of check-target.
	FreeBytes int64 `json:"freeBytes,omitempty"`
	// Of send and receive.
	Digest string `json:"digest,omitempty"`
}

func migrationKey(op string) string { return "migration/" + op }

func (m *Master) migration(op string) (Migration, int64, error) {
	it, err := m.KV.Get(migrationKey(op))
	if err != nil {
		return Migration{}, 0, err
	}
	var mg Migration
	err = json.Unmarshal(it.Value, &mg)
	return mg, it.Revision, err
}

// GetMigration returns the migration of an operation.
func (m *Master) GetMigration(op string) (Migration, error) {
	mg, _, err := m.migration(op)
	return mg, err
}

func (m *Master) putMigration(mg Migration, rev int64) (int64, error) {
	raw, err := json.Marshal(mg)
	if err != nil {
		return 0, err
	}
	return m.KV.Put(migrationKey(mg.Operation), raw, rev)
}

// openMigrations are those that have not ended.
func (m *Master) openMigrations() ([]Migration, error) {
	items, err := m.KV.List(migrationKey(""))
	if err != nil {
		return nil, err
	}
	var out []Migration
	for _, it := range items {
		var mg Migration
		if err := json.Unmarshal(it.Value, &mg); err != nil {
			return nil, err
		}
		if mg.Ended == "" {
			out = append(out, mg)
		}
	}
	slices.SortFunc(out, func(a, b Migration) int { return cmp.Compare(a.Operation, b.Operation) })
	return out, nil
}

// MigrationPlan says where an instance can go, and what that takes.
type MigrationPlan struct {
	Instance string `json:"instance"`
	Box      string `json:"box"`
	Workload string `json:"workload"`
	Node     string `json:"node"`
	// Blocked says why the instance cannot be migrated at all.
	Blocked string `json:"blocked,omitempty"`
	// Downtime: the instance stops before the new one starts.
	Downtime bool              `json:"downtime"`
	Volumes  []PlanVolume      `json:"volumes"`
	Targets  []MigrationTarget `json:"targets"`
}

// PlanVolume is a volume that goes along. Its limit does not: it belongs to
// the copy on the source.
type PlanVolume struct {
	Name string `json:"name"`
	cluster.VolumeUsage
}

// MigrationTarget is another node.
type MigrationTarget struct {
	Node string `json:"node"`
	// Reason is why it cannot take the instance; empty when it can.
	Reason string `json:"reason,omitempty"`
}

// candidate is an instance that may be migrated, with what decides where.
type candidate struct {
	a     Assignment
	w     manifest.Named[manifest.WorkloadSpec]
	rec   BoxRecord
	nodes []cluster.Node // with what is allocated now
	req   scheduler.Request
	used  int64 // by the volumes, as far as it is known
	all   map[string]Assignment
}

func (c candidate) node(name string) (cluster.Node, bool) {
	i := slices.IndexFunc(c.nodes, func(n cluster.Node) bool { return n.Name == name })
	if i < 0 {
		return cluster.Node{}, false
	}
	return c.nodes[i], true
}

// candidate loads instance id. blocked says why it cannot be migrated.
func (m *Master) candidate(id string, now time.Time) (c candidate, blocked string, err error) {
	if c.all, _, err = m.assignments(); err != nil {
		return c, "", err
	}
	a, ok := c.all[id]
	if !ok {
		return c, "", fmt.Errorf("instance %s: %w", id, store.ErrNotFound)
	}
	c.a = a
	byName, list, err := m.nodeMap()
	if err != nil {
		return c, "", err
	}
	c.nodes = withAllocations(list, c.all)
	if a.Job != "" {
		return c, "it is a run of a CronJob", nil
	}
	if a.Stop || a.Awaiting {
		return c, "it is not running", nil
	}
	if c.rec, err = m.GetBox(a.Box); errors.Is(err, store.ErrNotFound) {
		return c, "its Box is being deleted", nil
	} else if err != nil {
		return c, "", err
	}
	i := slices.IndexFunc(c.rec.Bundle.Workloads, func(w manifest.Named[manifest.WorkloadSpec]) bool { return currentFor(a, w) })
	if i < 0 || a.Replace || a.APIAccess != c.rec.apiAccessFor(a.Workload) {
		return c, "it is not of the current revision and is being replaced", nil
	}
	c.w = c.rec.Bundle.Workloads[i]
	from := byName[a.Node]
	if ok, why := from.Live(now, HeartbeatGrace); from.Fenced || !ok {
		return c, cmp.Or(why, "node is fenced") + ": " + a.Node, nil
	}
	if !ready(a, byName) {
		return c, "it is not ready", nil
	}
	if c.req, err = request(c.w.Spec); err != nil {
		return c, "", err
	}
	vols := c.req.RequiredVolumes
	c.req.RequiredVolumes = nil // they come along
	c.req.Arch, c.req.Now, c.req.HeartbeatGrace, c.req.SystemOnly = from.Arch, now, HeartbeatGrace, systemPlacement(a.Box, list)
	if len(vols) == 0 {
		return c, "", nil
	}
	if held, err := m.RestoreHoldActive(); err != nil {
		return c, "", err
	} else if held {
		return c, "the workers have not confirmed their volumes since the control plane was restored", nil
	}
	if !from.HasFeature(cluster.FeatureVolumeMove) {
		return c, fmt.Sprintf("%s cannot send volumes: its agent is too old, or its volumes are not on Btrfs", a.Node), nil
	}
	for _, v := range vols {
		if !from.HasVolume(v) {
			return c, fmt.Sprintf("%s does not report volume %s", a.Node, v), nil
		}
		for _, n := range list {
			if n.Name != a.Node && n.HasVolume(v) {
				return c, fmt.Sprintf("%s has a volume %s too", n.Name, v), nil
			}
		}
		for _, other := range c.all {
			if other.InstanceID != id && slices.Contains(other.Volumes, v) {
				return c, fmt.Sprintf("instance %s uses volume %s too", other.InstanceID, v), nil
			}
		}
		if u := from.VolumeUsage[v].UsedBytes; u != nil {
			c.used += int64(*u)
		}
	}
	c.req.DiskBytes = c.used + c.used/10 + migrationSpare
	return c, "", nil
}

// refuses says why node n cannot take the instance, or "".
func (c candidate) refuses(n cluster.Node) string {
	if n.Name == c.a.Node {
		return "the instance is there"
	}
	if _, why := scheduler.Fit(n, c.req); why != "" {
		return why
	}
	if len(c.a.Volumes) > 0 && !n.HasFeature(cluster.FeatureVolumeMove) {
		return "cannot receive volumes: its agent is too old, or its volumes are not on Btrfs"
	}
	return ""
}

// PlanMigration says where an instance can go. It changes nothing.
func (m *Master) PlanMigration(id string, now time.Time) (MigrationPlan, error) {
	c, blocked, err := m.candidate(id, now)
	if err != nil {
		return MigrationPlan{}, err
	}
	p := MigrationPlan{Instance: id, Box: c.a.Box, Workload: c.a.Workload, Node: c.a.Node, Blocked: blocked,
		Downtime: len(c.a.Volumes) > 0, Volumes: []PlanVolume{}, Targets: []MigrationTarget{}}
	if op, busy, err := m.Operations.Active(boxTarget(c.a.Box)); err != nil {
		return p, err
	} else if busy && !op.Phase.Terminal() && p.Blocked == "" {
		p.Blocked = "another operation is in progress for Box " + c.a.Box
	}
	from, _ := c.node(c.a.Node)
	for _, v := range c.a.Volumes {
		p.Volumes = append(p.Volumes, PlanVolume{Name: v, VolumeUsage: from.VolumeUsage[v]})
	}
	if blocked != "" { // before the request was known
		return p, nil
	}
	for _, n := range c.nodes {
		if n.Name != c.a.Node {
			p.Targets = append(p.Targets, MigrationTarget{Node: n.Name, Reason: c.refuses(n)})
		}
	}
	slices.SortFunc(p.Targets, func(a, b MigrationTarget) int { return cmp.Compare(a.Node, b.Node) })
	return p, nil
}

// MigrateInstance starts to migrate an instance to a node. It refuses, with
// ErrNotMigratable, what PlanMigration says is not possible.
func (m *Master) MigrateInstance(id, to, idempotencyKey, caller string, now time.Time) (operation.Operation, error) {
	print := id + "@" + to
	if idempotencyKey != "" {
		op, err := m.Operations.Requested(caller, idempotencyKey)
		if err == nil { // the instance may be gone by now
			if op.Type != OpMigrate || op.Fingerprint != print {
				return op, operation.ErrIdempotencyMismatch
			}
			return op, nil
		}
		if !errors.Is(err, store.ErrNotFound) {
			return op, err
		}
	}
	c, blocked, err := m.candidate(id, now)
	if err != nil {
		return operation.Operation{}, err
	}
	if blocked == "" {
		if n, ok := c.node(to); !ok {
			blocked = "there is no node " + to
		} else if why := c.refuses(n); why != "" {
			blocked = to + ": " + why
		}
	}
	if blocked != "" {
		return operation.Operation{}, fmt.Errorf("%w %s: %s", ErrNotMigratable, id, blocked)
	}
	_, also := volume.MoveTargets("", c.a.Volumes)
	op, err := m.Operations.CreateRequest(operation.Request{Type: OpMigrate, Target: boxTarget(c.a.Box), Also: also,
		IdempotencyKey: idempotencyKey, Fingerprint: print, Caller: caller})
	if err != nil {
		return op, err
	}
	source := c.a
	source.Status = nil
	mg := Migration{Operation: op.ID, Box: c.a.Box, Workload: c.a.Workload, Instance: id, From: c.a.Node, To: to, Stage: StageCheck,
		Volumes: []MigrationVolume{}, Attempt: 1, StartedAt: now.UTC(), MovedAt: now.UTC(), Source: &source, Epoch: m.epoch()}
	for _, v := range c.a.Volumes {
		mg.Volumes = append(mg.Volumes, MigrationVolume{Name: v})
	}
	if _, err := m.putMigration(mg, 0); err != nil && !errors.Is(err, store.ErrConflict) {
		_, terr := m.Operations.Transition(op.ID, nil, operation.Failed, "record the migration: "+err.Error())
		return op, errors.Join(err, terr)
	}
	m.changes.bump()
	m.notify(mg.Box)
	return op, nil
}

// epoch is the store's restore epoch (0 for a store without one).
func (m *Master) epoch() int64 {
	if e, ok := m.KV.(interface{ Epoch() int64 }); ok {
		return e.Epoch()
	}
	return 0
}

// MoveTasks are the steps that node must do now.
func (m *Master) MoveTasks(node string) ([]MoveTask, error) {
	open, err := m.openMigrations()
	if err != nil {
		return nil, err
	}
	var out []MoveTask
	for _, mg := range open {
		if mg.Epoch != m.epoch() {
			continue
		}
		out = append(out, mg.tasks(node)...)
	}
	return out, nil
}

func (mg Migration) tasks(node string) []MoveTask {
	var out []MoveTask
	add := func(on string, v MigrationVolume, step string) {
		if on == node {
			out = append(out, MoveTask{Operation: mg.Operation, Volume: v.Name, Step: step, Attempt: mg.Attempt,
				ID: v.ID, CreatedAt: v.CreatedAt, Generation: v.Generation + 1})
		}
	}
	for _, v := range mg.Volumes {
		switch mg.Stage {
		case StageCheck:
			if !v.SourceOK {
				add(mg.From, v, StepCheckSource)
			}
			if !v.TargetOK {
				add(mg.To, v, StepCheckTarget)
			}
		case StageCopy:
			if v.Verified {
				continue
			}
			if v.SourceDigest == "" {
				add(mg.From, v, StepSend)
			}
			if v.TargetDigest == "" {
				add(mg.To, v, StepReceive)
			}
			return out // one at a time
		case StageInstall:
			if !v.Installed {
				add(mg.To, v, StepInstall)
			}
		case StageConfirm:
			if !v.Confirmed {
				add(mg.To, v, StepConfirm)
			}
		case StageUndo:
			if mg.SourceStopped && !v.Released {
				add(mg.From, v, StepRelease)
			}
		}
	}
	return out
}

// MayStream reports whether node now sends, or receives, a volume.
func (m *Master) MayStream(node, op, vol, step string, attempt int) (bool, error) {
	mg, _, err := m.migration(op)
	if errors.Is(err, store.ErrNotFound) {
		return false, nil
	}
	if err != nil || mg.Ended != "" {
		return false, err
	}
	return slices.ContainsFunc(mg.tasks(node), func(t MoveTask) bool {
		return t.Volume == vol && t.Step == step && t.Attempt == attempt
	}), nil
}

// ReportMoves records how far node is. A report of a step that node is not
// doing (any more) is ignored.
func (m *Master) ReportMoves(node string, reports []MoveReport, now time.Time) error {
	for _, r := range reports {
		if err := m.reportMove(node, r, now); err != nil {
			return err
		}
	}
	return nil
}

func (m *Master) reportMove(node string, r MoveReport, now time.Time) error {
	for {
		mg, rev, err := m.migration(r.Operation)
		if errors.Is(err, store.ErrNotFound) {
			return nil
		}
		if err != nil {
			return err
		}
		if mg.Ended != "" || mg.Epoch != m.epoch() || !slices.ContainsFunc(mg.tasks(node), func(t MoveTask) bool {
			return t.Volume == r.Volume && t.Step == r.Step && t.Attempt == r.Attempt
		}) {
			return nil
		}
		v := &mg.Volumes[slices.IndexFunc(mg.Volumes, func(v MigrationVolume) bool { return v.Name == r.Volume })]
		before, work := *v, mg.Work
		if r.Work > 0 {
			mg.Work += r.Work
		}
		if r.Step == StepSend {
			v.SentBytes = max(v.SentBytes, r.Sent)
		}
		failure := ""
		switch {
		case r.Error != "":
			failure = fmt.Sprintf("volume %s: %s on %s: %s", r.Volume, r.Step, node, r.Error)
		case !r.Done:
		case r.Step == StepCheckSource:
			v.SourceOK, v.ID, v.CreatedAt, v.Generation, v.SizeBytes = true, r.ID, r.CreatedAt, r.Generation, r.SizeBytes
		case r.Step == StepCheckTarget:
			v.TargetOK, mg.TargetFree = true, r.FreeBytes
		case r.Step == StepSend:
			v.SourceDigest = r.Digest
		case r.Step == StepReceive:
			v.TargetDigest = r.Digest
		case r.Step == StepInstall:
			v.Installed = true
		case r.Step == StepConfirm:
			v.Confirmed = true
		case r.Step == StepRelease:
			v.Released = true
		}
		var progress []string
		if mg.Stage == StageCopy && failure == "" && v.SourceDigest != "" && v.TargetDigest != "" && !v.Verified {
			if v.SourceDigest == v.TargetDigest {
				v.Verified = true
				progress = append(progress, "volume "+v.Name+" is copied and verified")
			} else {
				failure = fmt.Sprintf("volume %s: the copy differs from the source", v.Name)
			}
		}
		if failure != "" {
			switch {
			case mg.Stage == StageCopy && mg.Attempt < MigrationAttempts:
				mg.again()
				progress = append(progress, failure+"; trying again")
			case mg.Stage == StageCheck || mg.Stage == StageCopy || mg.Stage == StageInstall:
				mg.undo(failure, now)
				progress = append(progress, failure)
			default:
				// Nothing else can be done than try again.
				return nil
			}
		}
		if *v == before && mg.Work == work && failure == "" {
			return nil
		}
		mg.MovedAt = now.UTC()
		_, err = m.putMigration(mg, rev)
		if errors.Is(err, store.ErrConflict) {
			continue
		}
		if err != nil {
			return err
		}
		for _, p := range progress {
			_, _ = m.Operations.RecordProgress(mg.Operation, p)
		}
		if r.Done || failure != "" {
			m.changes.bump()
			m.notify(mg.Box)
		}
		return nil
	}
}

// again starts the copy of the current volume over.
func (mg *Migration) again() {
	mg.Attempt++
	for i := range mg.Volumes {
		if v := &mg.Volumes[i]; !v.Verified {
			v.SourceDigest, v.TargetDigest, v.SentBytes = "", "", 0
		}
	}
}

func (mg *Migration) undo(why string, now time.Time) {
	mg.Failure, mg.Stage, mg.MovedAt = why, StageUndo, now.UTC()
}

// reconcileMigrate advances one migration by as much as is possible now.
func (m *Master) reconcileMigrate(op operation.Operation, now time.Time) error {
	mg, rev, err := m.migration(op.ID)
	if errors.Is(err, store.ErrNotFound) {
		if now.Sub(op.CreatedAt) < UnboundGrace {
			return nil
		}
		_, err = m.Operations.Transition(op.ID, nil, operation.Failed, "the migration was never recorded (the master stopped); nothing was changed")
		return err
	}
	if err != nil {
		return err
	}
	if op.Phase == operation.Pending {
		if op, err = m.Operations.Transition(op.ID, []operation.Phase{operation.Pending}, operation.Running, ""); err != nil {
			return err
		}
	}
	for range 20 { // each step is saved before the next begins
		if mg.Ended != "" {
			return m.endMigration(op, mg)
		}
		next, progress, err := m.migrateStep(op, mg, now)
		if err != nil {
			return err
		}
		if next == nil {
			return nil // wait
		}
		if next.Stage != mg.Stage {
			next.MovedAt = now.UTC()
		}
		if rev, err = m.putMigration(*next, rev); err != nil {
			return err
		}
		mg = *next
		if progress != "" {
			if _, err := m.Operations.RecordProgress(op.ID, progress); err != nil {
				return err
			}
		}
		m.changes.bump() // the workers have other steps
	}
	return nil
}

// migrateStep returns the record after one step, or nil to wait. What it does
// besides can be repeated: the record may not be saved.
func (m *Master) migrateStep(op operation.Operation, mg Migration, now time.Time) (*Migration, string, error) {
	mg.Volumes = slices.Clone(mg.Volumes)
	to := func(s MigrationStage, progress string) (*Migration, string, error) {
		mg.Stage = s
		return &mg, progress, nil
	}
	fail := func(format string, args ...any) (*Migration, string, error) {
		mg.undo(fmt.Sprintf(format, args...), now)
		return &mg, mg.Failure, nil
	}
	end := func(phase operation.Phase, note string) (*Migration, string, error) {
		mg.Stage, mg.Ended, mg.Note, mg.Source = StageDone, phase, note, nil
		return &mg, "", nil
	}
	every := func(ok func(MigrationVolume) bool) bool {
		return !slices.ContainsFunc(mg.Volumes, func(v MigrationVolume) bool { return !ok(v) })
	}
	late := now.Sub(mg.MovedAt) > MigrationPatience
	if mg.Epoch != m.epoch() {
		// What the workers did since the backup is not known here. The
		// restore hold finds out where the volumes are.
		if err := m.dropAwaiting(mg.NewInstance); err != nil {
			return nil, "", err
		}
		return end(operation.Failed, "the control plane was restored from a backup meanwhile")
	}
	if op.Phase == operation.Aborting && !mg.Stage.committed() && mg.Stage != StageUndo && mg.Stage != StageRestart {
		return fail("%s", op.Reason)
	}

	all, revs, err := m.assignments()
	if err != nil {
		return nil, "", err
	}
	nodes, _, err := m.nodeMap()
	if err != nil {
		return nil, "", err
	}
	source, sourceThere := all[mg.Instance]
	target, targetThere := all[mg.NewInstance]

	switch mg.Stage {
	case StageCheck:
		if !every(func(v MigrationVolume) bool { return v.SourceOK && v.TargetOK }) {
			if late {
				return fail("the workers did not check the volumes within %s", MigrationPatience)
			}
			return nil, "", nil
		}
		if mg.NewInstance == "" { // saved first, so that it is never placed twice
			mg.NewInstance = newInstanceID(mg.Box, mg.Workload)
			return &mg, "", nil
		}
		if !targetThere {
			why, err := m.reserveTarget(&mg, now)
			if err != nil {
				return nil, "", err
			}
			if why != "" {
				return fail("%s", why)
			}
		}
		if len(mg.Volumes) == 0 {
			return to(StageStart, fmt.Sprintf("starting %s on %s", mg.NewInstance, mg.To))
		}
		mg.SourceStopped = true
		return to(StageStop, fmt.Sprintf("stopping %s on %s", mg.Instance, mg.From))

	case StageStop:
		if sourceThere {
			if late {
				return fail("%s did not confirm within %s that %s stopped and its volumes are unmounted", mg.From, MigrationPatience, mg.Instance)
			}
			return nil, "", m.stop(source, revs[mg.Instance])
		}
		return to(StageCopy, "copying the volumes to "+mg.To)

	case StageCopy:
		if every(func(v MigrationVolume) bool { return v.Verified }) {
			return to(StageInstall, "")
		}
		if late {
			if mg.Attempt >= MigrationAttempts {
				return fail("copying the volumes made no progress for %s", MigrationPatience)
			}
			mg.again()
			mg.MovedAt = now.UTC()
			return &mg, fmt.Sprintf("no progress for %s; trying again", MigrationPatience), nil
		}
		return nil, "", nil

	case StageInstall:
		if every(func(v MigrationVolume) bool { return v.Installed }) {
			return to(StageStart, fmt.Sprintf("starting %s on %s", mg.NewInstance, mg.To))
		}
		if late {
			return fail("%s did not take the volumes within %s", mg.To, MigrationPatience)
		}
		return nil, "", nil

	case StageStart:
		switch s := trusted(target, nodes); {
		case !targetThere || target.Stop:
			return fail("%s was removed from %s", mg.NewInstance, mg.To)
		case target.Awaiting:
			target.Awaiting = false
			return nil, "", m.putAssignment(target, revs[mg.NewInstance])
		case nodes[mg.To].Fenced:
			return fail("%s was fenced", mg.To)
		case ready(target, nodes):
			if len(mg.Volumes) == 0 {
				return to(StageRetire, fmt.Sprintf("%s is ready; stopping %s on %s", mg.NewInstance, mg.Instance, mg.From))
			}
			return to(StageCommit, mg.NewInstance+" is ready")
		case s != nil && s.Phase == instance.PhaseFailed:
			reason := s.Reason
			if s.Exit != nil && s.Exit.OOMKilled {
				reason = "killed: out of memory"
			}
			return fail("%s failed on %s: %s", mg.NewInstance, mg.To, reason)
		case now.Sub(mg.MovedAt) > target.Spec.Deadline():
			return fail("%s was not ready on %s within %s", mg.NewInstance, mg.To, target.Spec.Deadline())
		}
		return nil, "", nil

	case StageRetire:
		if sourceThere && !late {
			return nil, "", m.stop(source, revs[mg.Instance])
		}
		return end(operation.Succeeded, "")

	case StageCommit:
		for _, v := range mg.Volumes {
			if err := volume.SwitchOwnership(m.KV, v.Name, volume.Ownership{Owner: mg.From, Generation: v.Generation},
				volume.Ownership{Owner: mg.To, Generation: v.Generation + 1}); err != nil {
				return nil, "", fmt.Errorf("volume %s: %w", v.Name, err)
			}
			if err := m.moveVolumeRequest(v.Name, mg.To); err != nil {
				return nil, "", err
			}
		}
		return to(StageConfirm, "the volumes belong to "+mg.To)

	case StageConfirm:
		// The source deletes its copies once the operation ends.
		if every(func(v MigrationVolume) bool { return v.Confirmed }) || late {
			return end(operation.Succeeded, "")
		}
		return nil, "", nil

	case StageUndo:
		if targetThere && target.Awaiting {
			return nil, "", errors.Join(m.dropAwaiting(mg.NewInstance), m.again(mg.Box))
		}
		if targetThere && !late {
			return nil, "", m.stop(target, revs[mg.NewInstance])
		}
		if targetThere {
			// Its volumes are copies, but it may still run.
			mg.Failure += fmt.Sprintf("; %s has not confirmed that %s stopped", mg.To, mg.NewInstance)
		}
		if !mg.SourceStopped {
			return end(failed(op), fmt.Sprintf("%s still runs on %s", mg.Instance, mg.From))
		}
		if targetThere {
			return end(failed(op), fmt.Sprintf("the volumes are unchanged on %s; apply the Box once %s has stopped", mg.From, mg.NewInstance))
		}
		if !late && (sourceThere || !every(func(v MigrationVolume) bool { return v.Released })) {
			if sourceThere {
				return nil, "", m.stop(source, revs[mg.Instance])
			}
			return nil, "", nil
		}
		if sourceThere {
			return end(failed(op), fmt.Sprintf("%s has not confirmed that %s stopped", mg.From, mg.Instance))
		}
		if mg.Restarted == "" {
			mg.Restarted = newInstanceID(mg.Box, mg.Workload)
		}
		return to(StageRestart, fmt.Sprintf("starting again on %s, with the volumes there", mg.From))

	case StageRestart:
		a, there := all[mg.Restarted]
		if !there {
			// Also on a cordoned node, and in room that was given away: the
			// data is there.
			return nil, "", errors.Join(m.placeLike(mg, mg.Restarted, mg.From, 0, false), m.again(mg.Box))
		}
		s := trusted(a, nodes)
		switch {
		case ready(a, nodes):
			return end(failed(op), fmt.Sprintf("it runs on %s again, as %s, with its volumes as they were", mg.From, mg.Restarted))
		case s != nil && s.Phase == instance.PhaseFailed:
			return end(failed(op), fmt.Sprintf("its volumes are unchanged on %s, but %s failed there: %s", mg.From, mg.Restarted, s.Reason))
		case now.Sub(mg.MovedAt) > a.Spec.Deadline():
			return end(failed(op), fmt.Sprintf("its volumes are unchanged on %s, but %s is not ready there after %s", mg.From, mg.Restarted, a.Spec.Deadline()))
		}
		return nil, "", nil
	}
	return nil, "", fmt.Errorf("migration %s: unknown stage %q", mg.Operation, mg.Stage)
}

// again has the controller look at box again now.
func (m *Master) again(box string) error {
	m.notify(box)
	return nil
}

func failed(op operation.Operation) operation.Phase {
	if op.Phase == operation.Aborting {
		return operation.Aborted
	}
	return operation.Failed
}

func (m *Master) endMigration(op operation.Operation, mg Migration) error {
	reason := mg.Note
	if mg.Failure != "" {
		reason = mg.Failure + "; " + mg.Note
	}
	if _, err := m.Operations.Transition(op.ID, []operation.Phase{operation.Running, operation.Aborting}, mg.Ended, reason); err != nil {
		return err
	}
	m.changes.bump() // the workers clean up what the move left
	// A drain or a replacement that was asked for meanwhile could not start.
	all, _, err := m.assignments()
	if err != nil {
		return err
	}
	nodes, _, err := m.nodeMap()
	if err != nil {
		return err
	}
	for _, a := range all {
		if a.Box != mg.Box || a.Job != "" || a.Stop || !a.Replace && (len(a.Volumes) > 0 || !evicting(nodes[a.Node])) {
			continue
		}
		rec, err := m.GetBox(mg.Box)
		if err != nil {
			return err
		}
		b := rec.Bundle
		if _, err := m.applyBox(&b, "", op.Caller, false, origin{action: ActionChange}); err != nil && !errors.Is(err, operation.ErrTargetBusy) {
			return err
		}
		break
	}
	return nil
}

// reserveTarget places the new instance, which holds the target's room, if
// everything still allows it; otherwise it says why not.
func (m *Master) reserveTarget(mg *Migration, now time.Time) (string, error) {
	m.sched.Lock()
	defer m.sched.Unlock()
	c, blocked, err := m.candidate(mg.Instance, now)
	if errors.Is(err, store.ErrNotFound) {
		return "the instance is gone", nil
	}
	if err != nil || blocked != "" {
		return blocked, err
	}
	n, ok := c.node(mg.To)
	if !ok {
		return "there is no node " + mg.To, nil
	}
	var size int64
	for _, v := range mg.Volumes {
		size += v.SizeBytes
	}
	if need := size + size/10 + migrationSpare; len(mg.Volumes) > 0 && mg.TargetFree < need {
		return fmt.Sprintf("%s: insufficient disk: need %d, have %d bytes", mg.To, need, mg.TargetFree), nil
	}
	c.req.DiskBytes = 0 // checked, with what the workers measured
	if why := c.refuses(n); why != "" {
		return mg.To + ": " + why, nil
	}
	for _, v := range mg.Volumes {
		// From now on a copy that the record does not name is not the volume.
		err := volume.EnsureOwnership(m.KV, v.Name, volume.Ownership{Owner: mg.From, Generation: v.Generation})
		if errors.Is(err, volume.ErrNotOwner) {
			return err.Error(), nil
		}
		if err != nil {
			return "", err
		}
	}
	return "", m.placeLike(*mg, mg.NewInstance, mg.To, 1, len(mg.Volumes) > 0)
}

// placeLike records instance id on node, of the same revision as the source.
// Its volumes are newer than the source's by the given number of generations.
func (m *Master) placeLike(mg Migration, id, node string, newer uint64, awaiting bool) error {
	n, err := m.Nodes.Get(node)
	if err != nil {
		return err
	}
	gen, err := m.nextGeneration()
	if err != nil {
		return err
	}
	a := *mg.Source
	a.InstanceID, a.Node, a.PlacementGeneration, a.PlacedEpoch, a.CreatedAt = id, node, gen, n.FenceEpoch, time.Now().UTC()
	a.Status, a.Stop, a.Replace, a.OOMRecorded, a.Awaiting, a.VolumeGenerations = nil, false, false, false, awaiting, nil
	for _, v := range mg.Volumes {
		if a.VolumeGenerations == nil {
			a.VolumeGenerations = map[string]uint64{}
		}
		a.VolumeGenerations[v.Name] = v.Generation + newer
	}
	if err := m.putAssignment(a, 0); !errors.Is(err, store.ErrConflict) {
		return err
	}
	return nil // placed already
}

// dropAwaiting removes a reservation, which no worker was told of.
func (m *Master) dropAwaiting(id string) error {
	it, err := m.KV.Get(assignKey(id))
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var a Assignment
	if err := json.Unmarshal(it.Value, &a); err != nil || !a.Awaiting {
		return err
	}
	if err := m.KV.Delete(assignKey(id), it.Revision); err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	return nil
}

// moveVolumeRequest has node hold the volume from now on: the source would
// create it anew, empty.
func (m *Master) moveVolumeRequest(name, node string) error {
	it, err := m.KV.Get(volumeRequestKey(name))
	if errors.Is(err, store.ErrNotFound) {
		return nil
	}
	if err != nil {
		return err
	}
	var req VolumeRequest
	if err := json.Unmarshal(it.Value, &req); err != nil || req.Node == node {
		return err
	}
	req.Node = node
	raw, err := json.Marshal(req)
	if err != nil {
		return err
	}
	_, err = m.KV.Put(volumeRequestKey(name), raw, it.Revision)
	return err
}

func newInstanceID(box, workload string) string {
	b := make([]byte, 4)
	_, _ = rand.Read(b)
	return strings.Join([]string{box, workload, hex.EncodeToString(b)}, "-")
}

// migrating reports whether box is reserved by a migration.
func (m *Master) migrating(box string) (bool, error) {
	op, ok, err := m.Operations.Active(boxTarget(box))
	return ok && op.Type == OpMigrate && !op.Phase.Terminal(), err
}

// String shows a step in the log of a worker.
func (t MoveTask) String() string {
	return t.Step + " " + t.Volume + " (move " + t.Operation + ", attempt " + strconv.Itoa(t.Attempt) + ")"
}
