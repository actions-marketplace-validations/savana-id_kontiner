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

// CordonNode keeps new instances off a node (operator identity only), as
// `kt node cordon` does. Those that run there stay. It is no error when the
// node is cordoned already, and ErrNotFound when there is none.
func (c *Client) CordonNode(ctx context.Context, node string) (*Node, error) {
	return c.nodeAction(ctx, node, "cordon")
}

// UncordonNode lets new instances on a node again (operator identity only),
// as `kt node uncordon` does. It also ends a drain; what has moved away does
// not come back by itself. A fenced node takes none until it is unfenced. It
// is no error when the node is not cordoned, and ErrNotFound when there is
// none.
func (c *Client) UncordonNode(ctx context.Context, node string) (*Node, error) {
	return c.nodeAction(ctx, node, "uncordon")
}

func (c *Client) nodeAction(ctx context.Context, node, action string) (*Node, error) {
	var n Node
	if err := c.do(ctx, http.MethodPost, "/api/"+APIVersion+"/nodes/"+url.PathEscape(node)+"/"+action, nil, nil, &n); err != nil {
		return nil, err
	}
	return &n, nil
}

// JoinToken lets one worker join the cluster, until ExpiresAt.
type JoinToken struct {
	// Token is a secret, for `kt node join` to ask for. The master keeps only
	// a hash of it.
	Token     string    `json:"token"`
	ExpiresAt time.Time `json:"expiresAt"`
	// CASHA256 is the fingerprint of the cluster CA, for --ca-sha256.
	CASHA256 string `json:"caSha256"`
	// Version is the master's. A worker must not be newer.
	Version string `json:"version"`
}

// CreateJoinToken issues a token for one worker, as `kt node token create`
// does (operator identity only). It is valid for ttl: at most 24 hours, and
// one hour when ttl is 0. A master too old to say with what CA is
// ErrIncompatible.
func (c *Client) CreateJoinToken(ctx context.Context, ttl time.Duration) (*JoinToken, error) {
	req := struct {
		TTL string `json:"ttl,omitempty"`
	}{}
	if ttl != 0 {
		req.TTL = ttl.String()
	}
	body, err := json.Marshal(req)
	if err != nil {
		return nil, err
	}
	var t JoinToken
	if err := c.do(ctx, http.MethodPost, "/api/"+APIVersion+"/enrollment-tokens", http.Header{"Content-Type": {"application/json"}}, body, &t); err != nil {
		return nil, err
	}
	if t.CASHA256 == "" || t.ExpiresAt.IsZero() {
		return nil, &APIError{Status: http.StatusConflict, Code: "incompatible_version", Message: "this master is too old to issue a token with its CA: upgrade it"}
	}
	return &t, nil
}

// What a drain does to an instance.
const (
	DrainMoves    = "moves"    // a replacement starts on another node
	DrainStays    = "stays"    // it keeps running on the node; Reason says why
	DrainStops    = "stops"    // it stops without a replacement
	DrainFinishes = "finishes" // a CronJob run: it ends by itself
)

// DrainPreview is what draining a node would do.
type DrainPreview struct {
	Node string `json:"node"`
	// Version stands for this outcome: see DrainOptions.
	Version  string `json:"version"`
	Draining bool   `json:"draining"` // it is being drained already
	// Busy names the Boxes on the node with an operation in progress. What a
	// drain does to them cannot be told until it ends.
	Busy []string `json:"busy,omitempty"`
	// Workloads are those that change or have an instance on the node.
	Workloads []DrainWorkload `json:"workloads"`
	// Nodes are the other nodes, with their capacity before and after.
	Nodes    []DrainTarget `json:"nodes"`
	Warnings []string      `json:"warnings,omitempty"`
}

// DrainWorkload is what a drain does to a workload, or to the runs of a
// CronJob, which have only Instances.
type DrainWorkload struct {
	Box       string          `json:"box"`
	Workload  string          `json:"workload"`
	CronJob   bool            `json:"cronJob,omitempty"`
	Revision  int64           `json:"revision"`
	Replicas  int             `json:"replicas"`
	Instances []DrainInstance `json:"instances"`
	// Targets are the nodes that the replacements are expected on.
	Targets []string `json:"targets,omitempty"`
	// Ready is the number of ready instances on all nodes: now, at the lowest
	// point, and in the end. Downtime means that it falls to 0.
	Ready      int  `json:"ready"`
	MinReady   int  `json:"minReady"`
	ReadyAfter int  `json:"readyAfter"`
	Downtime   bool `json:"downtime"`
	// Reason says why the drain cannot finish for this workload.
	Reason string `json:"reason,omitempty"`
}

// DrainInstance is an instance and what a drain does to it. Those on other
// nodes are listed only when they are replaced too.
type DrainInstance struct {
	ID      string `json:"id"`
	Node    string `json:"node"`
	Outcome string `json:"outcome"`
	Reason  string `json:"reason,omitempty"`
}

// DrainTarget is another node and what is allocated on it.
type DrainTarget struct {
	Name string `json:"name"`
	// Unavailable says why it takes no new instances; empty when it does.
	Unavailable    string    `json:"unavailable,omitempty"`
	Allocatable    Resources `json:"allocatable"`
	Allocated      Resources `json:"allocated"`
	AllocatedAfter Resources `json:"allocatedAfter"`
}

// DrainOptions tune DrainNode.
type DrainOptions struct {
	// IfVersion, when set, drains only if that would still do what the
	// DrainPreview with this Version showed. Else it fails with
	// ErrPrecondition, or with ErrConflict while a Box on the node is
	// changing, and nothing changes. A master too old for it is
	// ErrIncompatible.
	IfVersion string
}

// DrainStatus is what is left on a node.
type DrainStatus struct {
	Node     string `json:"node"`
	Draining bool   `json:"draining"`
	// Done means that only blocked instances are left.
	Done      bool             `json:"done"`
	Remaining []DrainRemaining `json:"remaining"`
	// Operations are those that DrainNode started: follow them with
	// WaitOperation.
	Operations []string `json:"operations,omitempty"`
}

// DrainRemaining is an instance that is still on the node.
type DrainRemaining struct {
	Instance string `json:"instance"`
	Box      string `json:"box"`
	Workload string `json:"workload"`
	// Blocked says why it stays; empty while it is being replaced.
	Blocked string `json:"blocked,omitempty"`
}

// PreviewDrain returns what draining a node would do now (operator identity
// only), without changing anything. It assumes that new instances become
// ready. A master too old for it is ErrIncompatible.
func (c *Client) PreviewDrain(ctx context.Context, node string) (*DrainPreview, error) {
	var p DrainPreview
	if err := c.do(ctx, http.MethodGet, drainPath(node)+"/preview", nil, nil, &p); err != nil {
		return nil, oldDrain(err)
	}
	return &p, nil
}

// DrainNode keeps new instances off a node and moves those without volumes to
// other nodes (operator identity only), as `kt node drain` does. It returns
// once that has started: follow it with GetDrain. UncordonNode ends it. After
// an error other than those of DrainOptions the drain may have started: GetDrain
// tells. With IfVersion a call that fails in transport is not retried.
func (c *Client) DrainNode(ctx context.Context, node string, o DrainOptions) (*DrainStatus, error) {
	var st DrainStatus
	if o.IfVersion != "" {
		// Not retried: if the first try did start the drain, the second would
		// be ErrPrecondition, as if nothing had changed.
		if err := c.once(ctx, http.MethodPost, drainPath(node)+"/versions/"+url.PathEscape(o.IfVersion), nil, nil, &st); err != nil {
			return nil, oldDrain(err)
		}
		return &st, nil
	}
	if err := c.do(ctx, http.MethodPost, drainPath(node), nil, nil, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

// GetDrain returns what is left on a node (operator identity only).
func (c *Client) GetDrain(ctx context.Context, node string) (*DrainStatus, error) {
	var st DrainStatus
	if err := c.do(ctx, http.MethodGet, drainPath(node), nil, nil, &st); err != nil {
		return nil, err
	}
	return &st, nil
}

func drainPath(node string) string {
	return "/api/" + APIVersion + "/nodes/" + url.PathEscape(node) + "/drain"
}

// oldDrain tells a master without the route from one without the node.
func oldDrain(err error) error {
	var e *APIError
	if errors.As(err, &e) && e.Code == "unknown" && (e.Status == http.StatusNotFound || e.Status == http.StatusMethodNotAllowed) {
		return fmt.Errorf("%w: this master cannot preview a drain; upgrade it", ErrIncompatible)
	}
	return err
}
