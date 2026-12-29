package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/url"
	"strings"
	"time"
)

// ActionOptions tune Rollback, RestartWorkload, DeleteInstance, and
// DeleteBox.
type ActionOptions struct {
	// IdempotencyKey identifies this request (at most 128 characters).
	// Empty: a random key, reused for the retries of this call. Reusing a
	// key for a different request fails with ErrConflict.
	IdempotencyKey string
	// IfRevision, when not 0, makes a Rollback or DeleteBox only if the
	// Box's desired revision is still this one; otherwise it fails with
	// ErrPrecondition and changes nothing. A master too old for it refuses
	// the call, and the error is ErrIncompatible. The other actions do not have it: they
	// fail when it is set.
	IfRevision int64
}

// Rollback returns a Box to an earlier revision: toRevision, or with 0 the
// last successful one. It is a new operation; follow it with
// WaitOperation. ErrConflict when there is no revision to return to or
// another operation is running on the Box.
func (c *Client) Rollback(ctx context.Context, box string, toRevision int64, o ActionOptions) (*Result, error) {
	body, err := json.Marshal(struct {
		ToRevision int64 `json:"toRevision"`
		IfRevision int64 `json:"ifRevision,omitempty"`
	}{toRevision, o.IfRevision})
	if err != nil {
		return nil, err
	}
	conditional := o.IfRevision != 0
	o.IfRevision = 0 // it is in the body
	r, err := c.action(ctx, http.MethodPost, "/boxes/"+url.PathEscape(box)+"/rollback", body, o)
	var e *APIError
	if conditional && errors.As(err, &e) && e.Code == "invalid" && strings.Contains(e.Message, `unknown field "ifRevision"`) {
		return nil, fmt.Errorf("%w: this master cannot roll back only if the revision is still the same; upgrade it", ErrIncompatible)
	}
	return r, err
}

// RestartWorkload replaces every instance of a workload with a rolling
// update, as `kt rollout restart` does: a new revision with the
// workload's restartedAt set to now.
func (c *Client) RestartWorkload(ctx context.Context, box, workload string, o ActionOptions) (*Result, error) {
	return c.action(ctx, http.MethodPost, "/boxes/"+url.PathEscape(box)+"/workloads/"+url.PathEscape(workload)+"/restart", nil, o)
}

// DeleteInstance replaces one instance, as `kt delete instance` does: its
// replacement is ready before it stops (an instance with volumes stops
// first). A CronJob run is only stopped, and a finished one is removed
// from its CronJob's history. Result.OperationID is empty when no new
// operation was started: for a CronJob run, and when an operation already
// in progress for the Box does the replacement.
func (c *Client) DeleteInstance(ctx context.Context, id string, o ActionOptions) (*Result, error) {
	return c.action(ctx, http.MethodDelete, "/instances/"+url.PathEscape(id), nil, o)
}

// DeleteBox removes a Box (operator identity only): its Workloads,
// Services, and Ingresses go, its Volumes stay. Follow the operation with
// WaitOperation. With IfRevision it deletes only what the caller saw: a Box
// that was deleted and applied again has other revisions.
func (c *Client) DeleteBox(ctx context.Context, box string, o ActionOptions) (*Result, error) {
	if o.IfRevision != 0 {
		body, err := json.Marshal(struct {
			IfRevision int64 `json:"ifRevision"`
		}{o.IfRevision})
		if err != nil {
			return nil, err
		}
		o.IfRevision = 0 // it is in the body
		r, err := c.action(ctx, http.MethodPost, "/boxes/"+url.PathEscape(box)+"/delete", body, o)
		var e *APIError
		if errors.As(err, &e) && e.Code == "unknown" && (e.Status == http.StatusNotFound || e.Status == http.StatusMethodNotAllowed) { // the route
			return nil, fmt.Errorf("%w: this master cannot delete a Box only if the revision is still the same; upgrade it", ErrIncompatible)
		}
		return r, err
	}
	return c.action(ctx, http.MethodDelete, "/boxes/"+url.PathEscape(box), nil, o)
}

// action sends a mutation that answers with an operation's result.
func (c *Client) action(ctx context.Context, method, path string, body []byte, o ActionOptions) (*Result, error) {
	if o.IfRevision != 0 {
		return nil, errors.New("sdk: IfRevision is only for Rollback and DeleteBox")
	}
	key := o.IdempotencyKey
	if key == "" {
		key = NewIdempotencyKey()
	}
	if len(key) > 128 {
		return nil, fmt.Errorf("sdk: idempotency key longer than 128 characters")
	}
	h := http.Header{"Idempotency-Key": {key}}
	if body != nil {
		h.Set("Content-Type", "application/json")
	}
	var r Result
	if err := c.do(ctx, method, "/api/"+APIVersion+path, h, body, &r); err != nil {
		return nil, err
	}
	r.IdempotencyKey = key
	return &r, nil
}

// AbortOperation stops an operation that is still running; reason is
// recorded with it. A deployer may only abort its own applies. ErrConflict
// when the operation cannot be aborted (it has ended, it is a
// delete, or it is a migration whose new instance is ready).
func (c *Client) AbortOperation(ctx context.Context, id, reason string) (*Operation, error) {
	body, err := json.Marshal(struct {
		Reason string `json:"reason"`
	}{reason})
	if err != nil {
		return nil, err
	}
	var op Operation
	path := "/api/" + APIVersion + "/operations/" + url.PathEscape(id) + "/abort"
	if err := c.do(ctx, http.MethodPost, path, http.Header{"Content-Type": {"application/json"}}, body, &op); err != nil {
		return nil, err
	}
	return &op, nil
}

// ListInstances returns every instance, CronJob runs included, of the
// Boxes the identity may use, sorted by Box then ID.
func (c *Client) ListInstances(ctx context.Context) ([]Instance, error) {
	return listOf[Instance](ctx, c, "instances")
}

// CronJob is a CronJob of a Box's desired revision, with its schedule state
// and recent runs.
type CronJob struct {
	Box               string    `json:"box"`
	Name              string    `json:"name"`
	Schedule          string    `json:"schedule"`
	TimeZone          string    `json:"timeZone,omitempty"`
	ConcurrencyPolicy string    `json:"concurrencyPolicy"`
	Suspend           bool      `json:"suspend"`
	Image             string    `json:"image"`
	Active            int       `json:"active"` // runs in progress
	LastSchedule      time.Time `json:"lastSchedule,omitempty"`
	NextSchedule      time.Time `json:"nextSchedule,omitempty"`
	// Waiting says why a due run has not started yet (no node fits).
	Waiting string    `json:"waiting,omitempty"`
	Runs    []CronRun `json:"runs"` // oldest first
}

// Phases of a CronJob run.
const (
	RunRunning   = "Running"
	RunSucceeded = "Succeeded"
	RunFailed    = "Failed"
	RunSkipped   = "Skipped" // not started: concurrency policy or missed deadline
)

// CronRun is one run of a CronJob.
type CronRun struct {
	Instance  string    `json:"instance,omitempty"` // empty for a skipped run
	Node      string    `json:"node,omitempty"`
	Revision  int64     `json:"revision"`
	Scheduled time.Time `json:"scheduled"`
	Started   time.Time `json:"started,omitempty"`
	Finished  time.Time `json:"finished,omitempty"`
	Phase     string    `json:"phase"`
	Reason    string    `json:"reason,omitempty"` // e.g. "exited with code 6"
}

// ListCronJobs returns the CronJobs of the Boxes the identity may use.
func (c *Client) ListCronJobs(ctx context.Context) ([]CronJob, error) {
	return listOf[CronJob](ctx, c, "cronjobs")
}
