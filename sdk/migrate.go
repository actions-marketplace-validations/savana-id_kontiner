package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"time"
)

// MigrationPlan says where an instance can go, and what that takes.
type MigrationPlan struct {
	Instance string `json:"instance"`
	Box      string `json:"box"`
	Workload string `json:"workload"`
	Node     string `json:"node"` // where it runs now
	// Blocked is why it cannot be migrated now, wherever to; "" when it can.
	Blocked string `json:"blocked,omitempty"`
	// Downtime: the instance has volumes, so it stops before the new one
	// starts, for as long as they take to copy.
	Downtime bool              `json:"downtime"`
	Volumes  []MigrationVolume `json:"volumes"`
	Targets  []MigrationTarget `json:"targets"` // every other node
}

// MigrationVolume is a volume that goes along with an instance.
type MigrationVolume struct {
	Name string `json:"name"`
	// VolumeUsage is what it holds, and its limit. The limit does not go
	// along: set it again on the new node.
	VolumeUsage
}

// MigrationTarget is a node that an instance may be migrated to.
type MigrationTarget struct {
	Node string `json:"node"`
	// Reason is why it cannot take the instance; "" when it can.
	Reason string `json:"reason,omitempty"`
}

// Stages of a Migration, in order. One that fails or is aborted before
// MigrationCommit goes through MigrationUndo and MigrationRestart instead.
const (
	MigrationCheck   = "check"   // the workers look at the volumes; the instance runs
	MigrationStop    = "stop"    // the instance stops
	MigrationCopy    = "copy"    // the volumes are sent and compared
	MigrationInstall = "install" // the new node takes them
	MigrationStart   = "start"   // the new instance starts
	MigrationCommit  = "commit"  // it is ready; no way back from here
	MigrationConfirm = "confirm" // the new node owns the volumes
	MigrationRetire  = "retire"  // without volumes: the old instance stops
	MigrationUndo    = "undo"    // the new instance stops, the old node gets the volumes back
	MigrationRestart = "restart" // the instance starts again on the old node
	MigrationDone    = "done"
)

// Migration is how far a migration is.
type Migration struct {
	Operation string `json:"operation"`
	Phase     string `json:"phase"` // of the operation: see Terminal
	// Reason says, for one that failed or was aborted, why, and where the
	// instance and its volumes are now.
	Reason   string `json:"reason,omitempty"`
	Box      string `json:"box"`
	Workload string `json:"workload"`
	Instance string `json:"instance"` // the one that was to move
	From     string `json:"from"`
	To       string `json:"to"`
	Stage    string `json:"stage"`
	// NewInstance is the instance on To. It is there to stay only once Phase
	// is PhaseSucceeded. Restarted runs on From again after a failure.
	NewInstance string `json:"newInstance,omitempty"`
	Restarted   string `json:"restarted,omitempty"`
	// Attempt counts how often the volumes were sent, from 1.
	Attempt   int           `json:"attempt"`
	Volumes   []MovedVolume `json:"volumes"`
	StartedAt time.Time     `json:"startedAt"`
	Progress  []Progress    `json:"progress"`
}

// MovedVolume is a volume of a Migration.
type MovedVolume struct {
	Name string `json:"name"`
	// SizeBytes is about what it holds. SentBytes, what was sent so far, can
	// end up a little lower or higher.
	SizeBytes int64 `json:"sizeBytes"`
	SentBytes int64 `json:"sentBytes"`
	// Verified: the copy on the new node is the same as the source.
	Verified bool `json:"verified"`
}

// MigrationTargets returns the nodes that an instance can be migrated to
// (operator identity only). It changes nothing.
func (c *Client) MigrationTargets(ctx context.Context, instance string) (*MigrationPlan, error) {
	var p MigrationPlan
	if err := c.do(ctx, http.MethodGet, "/api/"+APIVersion+"/instances/"+url.PathEscape(instance)+"/targets", nil, nil, &p); err != nil {
		return nil, oldForMigrations(err)
	}
	return &p, nil
}

// MigrateInstance moves one instance, with its volumes, to a node (operator
// identity only). Without volumes the new instance is ready before the old
// one stops; with volumes the instance is down while they are copied.
// ErrConflict, before anything changes, when MigrationTargets says that it is
// not possible. Follow Result.OperationID with GetMigration or WaitOperation.
// AbortOperation takes it back, until the new instance is ready.
func (c *Client) MigrateInstance(ctx context.Context, instance, node string, o ActionOptions) (*Result, error) {
	body, err := json.Marshal(struct {
		Node string `json:"node"`
	}{node})
	if err != nil {
		return nil, err
	}
	r, err := c.action(ctx, http.MethodPost, "/instances/"+url.PathEscape(instance)+"/migrate", body, o)
	return r, oldForMigrations(err)
}

// GetMigration returns how far the migration of an operation is (operator
// identity only).
func (c *Client) GetMigration(ctx context.Context, operation string) (*Migration, error) {
	var m Migration
	if err := c.do(ctx, http.MethodGet, "/api/"+APIVersion+"/migrations/"+url.PathEscape(operation), nil, nil, &m); err != nil {
		return nil, oldForMigrations(err)
	}
	return &m, nil
}

func oldForMigrations(err error) error {
	var e *APIError
	if errors.As(err, &e) && e.Code == "unknown" && (e.Status == http.StatusNotFound || e.Status == http.StatusMethodNotAllowed) { // the route
		return fmt.Errorf("%w: this master cannot migrate instances; upgrade it", ErrIncompatible)
	}
	return err
}
