package sdk

import (
	"context"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// How a Revision was made (Revision.Action).
const (
	ActionApply    = "apply"    // a manifest
	ActionChange   = "change"   // a patch, or a change by the master itself
	ActionRestart  = "restart"  // RestartWorkload
	ActionRollback = "rollback" // an earlier revision again
)

// Kinds of a RevisionChange (RevisionChange.Change).
const (
	ChangeAdded   = "added"
	ChangeRemoved = "removed"
	ChangeChanged = "changed"
)

// Revision is one entry of a Box's history. It names what changed but holds
// no environment variables, file contents, or Secrets.
type Revision struct {
	Revision      int64     `json:"revision"`
	CreatedAt     time.Time `json:"createdAt"`
	Current       bool      `json:"current,omitempty"`       // the desired revision
	LastSucceeded bool      `json:"lastSucceeded,omitempty"` // the last one that rolled out
	// Action is empty for a revision recorded by a master that did not
	// keep it yet.
	Action       string `json:"action,omitempty"`
	RolledBackTo int64  `json:"rolledBackTo,omitempty"` // the revision that a rollback restored
	// Operation recorded the revision and rolled it out, for Caller; Phase
	// and Reason are its result. All are empty when it is not known.
	Operation string `json:"operation,omitempty"`
	Caller    string `json:"caller,omitempty"`
	Phase     string `json:"phase,omitempty"`
	Reason    string `json:"reason,omitempty"`
	// Changes is what differs from the revision before. It is empty when
	// only the manifest's replicas of an autoscaled workload changed.
	Changes []RevisionChange `json:"changes"`
}

// RevisionChange is a member of the Box that a revision added, removed, or
// changed. Fields is only set for one that changed, and not for an object
// of a plugin kind.
type RevisionChange struct {
	Kind   string        `json:"kind"`
	Name   string        `json:"name"`
	Change string        `json:"change"`
	Fields []FieldChange `json:"fields,omitempty"`
}

// FieldChange names a field as in the manifest; those of a CronJob's job
// begin with "job.". configContents and secretContents stand for the
// contents of the Configs and Secrets that a workload uses. From and To are
// set for the image and the number of replicas only.
type FieldChange struct {
	Name string `json:"name"`
	From string `json:"from,omitempty"`
	To   string `json:"to,omitempty"`
}

// RevisionOptions select a page of ListRevisions.
type RevisionOptions struct {
	// Before returns only revisions below this one (0: from the current one).
	Before int64
	// Limit is how many to return, at most 200 (0: 50).
	Limit int
}

// RevisionPage is a page of a Box's history, newest first.
type RevisionPage struct {
	Items []Revision `json:"items"`
	// Next is the Before of the following page, 0 on the last one.
	Next int64 `json:"next,omitempty"`
}

// ListRevisions returns a page of a Box's history. ErrNotFound for a Box
// that does not exist. A master too old to list revisions answers with an
// APIError of status 404 that is not ErrNotFound.
func (c *Client) ListRevisions(ctx context.Context, box string, o RevisionOptions) (*RevisionPage, error) {
	q := url.Values{}
	if o.Before != 0 {
		q.Set("before", strconv.FormatInt(o.Before, 10))
	}
	if o.Limit != 0 {
		q.Set("limit", strconv.Itoa(o.Limit))
	}
	path := "/api/" + APIVersion + "/boxes/" + url.PathEscape(box) + "/revisions"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var p RevisionPage
	if err := c.do(ctx, http.MethodGet, path, nil, nil, &p); err != nil {
		return nil, err
	}
	return &p, nil
}

// GetRevision returns one entry of a Box's history.
func (c *Client) GetRevision(ctx context.Context, box string, revision int64) (*Revision, error) {
	var r Revision
	path := "/api/" + APIVersion + "/boxes/" + url.PathEscape(box) + "/revisions/" + strconv.FormatInt(revision, 10)
	if err := c.do(ctx, http.MethodGet, path, nil, nil, &r); err != nil {
		return nil, err
	}
	return &r, nil
}
