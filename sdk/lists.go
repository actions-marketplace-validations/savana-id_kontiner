package sdk

import (
	"context"
	"encoding/json"
	"net/http"
	"time"
)

// Items for a deployer identity are limited to the Boxes it may use, in
// every list below.

// BoxSummary is a Box as ListBoxes returns it; GetBox has its details.
type BoxSummary struct {
	Name                  string `json:"name"`
	Revision              int64  `json:"revision"`
	LastSucceededRevision int64  `json:"lastSucceededRevision,omitempty"`
	LastOperation         string `json:"lastOperation,omitempty"` // an operation ID
	LastOperationPhase    string `json:"lastOperationPhase,omitempty"`
	// Instances and Ready count the Box's instances.
	Instances int       `json:"instances"`
	Ready     int       `json:"ready"`
	UpdatedAt time.Time `json:"updatedAt"`
}

// WorkloadSummary is a workload of a Box's desired revision; GetWorkload
// has its details.
type WorkloadSummary struct {
	Box       string `json:"box"`
	Name      string `json:"name"`
	Image     string `json:"image"`
	Replicas  int    `json:"replicas"`  // wanted
	Instances int    `json:"instances"` // placed
	Ready     int    `json:"ready"`
	Revision  int64  `json:"revision"`
	// Requests and Limits are per replica, as in Workload. A master too old
	// to send them leaves both 0; a workload always has requests.
	Requests Resources `json:"requests"`
	Limits   Resources `json:"limits"`
	// LastOOM is the last time that one of its instances was killed for using
	// more memory than its limit; it stays after the instance is replaced. It
	// is nil when none was reported, and when the master or the worker is too
	// old to say.
	LastOOM *OOMKill `json:"lastOOM,omitempty"`
}

// OOMKill is an instance that was killed for running out of memory. Each kill
// has another Instance.
type OOMKill struct {
	Instance string `json:"instance"`
	Node     string `json:"node"`
	Revision int64  `json:"revision"`
	// ReportedAt is when the master first heard of it, by its own clock: later
	// than the kill when the worker could not reach it.
	ReportedAt time.Time `json:"reportedAt"`
}

// Service is a Service of a Box's desired revision.
type Service struct {
	Box        string `json:"box"`
	Name       string `json:"name"`
	Workload   string `json:"workload"`
	Protocol   string `json:"protocol"`
	Port       int    `json:"port"`
	TargetPort int    `json:"targetPort"`
	Endpoints  int    `json:"endpoints"` // ready instances it reaches
	Type       string `json:"type"`      // ClusterIP or NodePort
	NodePort   int    `json:"nodePort,omitempty"`
	// ShareWith are the other Boxes that may reach the Service.
	ShareWith []string `json:"shareWith,omitempty"`
}

// Ingress is an Ingress of a Box's desired revision.
type Ingress struct {
	Box      string `json:"box"`
	Name     string `json:"name"`
	Host     string `json:"host"`
	Path     string `json:"path"`
	Service  string `json:"service"`
	TLSRef   string `json:"tlsRef,omitempty"`
	Backends int    `json:"backends"` // ready instances behind it
}

// Statuses of a Volume.
const (
	VolumeReady    = "Ready"
	VolumeCreating = "Creating"
	VolumeMissing  = "Missing" // declared, but no node has it
)

// Volume is a named volume. It outlives the Box that declares it.
type Volume struct {
	Name   string `json:"name"`
	Status string `json:"status"`
	// RequestedOn is the node a new volume was requested on.
	RequestedOn string   `json:"requestedOn,omitempty"`
	Box         string   `json:"box,omitempty"` // the Box that declares it, if any
	Nodes       []string `json:"nodes"`         // nodes that hold a copy
	// Owner and Generation are set once the volume has been moved.
	Owner      string `json:"owner,omitempty"`
	Generation uint64 `json:"generation,omitempty"`
	UsedBy     string `json:"usedBy,omitempty"` // the running instance that mounts it
	// Usage is nil when it is not known: the worker's filesystem has no
	// quotas, the worker is silent, or it or the master is older.
	Usage *VolumeUsage `json:"usage,omitempty"`
}

// VolumeUsage is what a volume uses and may use, by the quota of its
// filesystem. A volume can also run out of space because its node does: see
// Node.FreeDiskBytes.
type VolumeUsage struct {
	// UsedBytes is nil when it is not known. 0 means that it is empty.
	UsedBytes *uint64 `json:"usedBytes,omitempty"`
	// LimitBytes is the volume's own limit. When it is nil, Unlimited says
	// that there is none; without that, it is not known.
	LimitBytes *uint64 `json:"limitBytes,omitempty"`
	Unlimited  bool    `json:"unlimited,omitempty"`
}

// ListBoxes returns every Box the identity may use, sorted by name.
func (c *Client) ListBoxes(ctx context.Context) ([]BoxSummary, error) {
	return listOf[BoxSummary](ctx, c, "boxes")
}

// ListWorkloads returns the workloads of the Boxes the identity may use.
func (c *Client) ListWorkloads(ctx context.Context) ([]WorkloadSummary, error) {
	return listOf[WorkloadSummary](ctx, c, "workloads")
}

// ListServices returns the Services of the Boxes the identity may use.
func (c *Client) ListServices(ctx context.Context) ([]Service, error) {
	return listOf[Service](ctx, c, "services")
}

// ListIngresses returns the Ingresses of the Boxes the identity may use.
func (c *Client) ListIngresses(ctx context.Context) ([]Ingress, error) {
	return listOf[Ingress](ctx, c, "ingresses")
}

// ListVolumes returns the volumes. A deployer identity sees only those
// that one of its Boxes declares.
func (c *Client) ListVolumes(ctx context.Context) ([]Volume, error) {
	return listOf[Volume](ctx, c, "volumes")
}

// VolumeRequest is a volume that a node was asked to create.
type VolumeRequest struct {
	Name      string    `json:"name"`
	Node      string    `json:"node"`
	CreatedBy string    `json:"createdBy,omitempty"`
	CreatedAt time.Time `json:"createdAt"`
}

// CreateVolume asks a node to create an empty volume. The node does so when it
// next reports: until then ListVolumes shows it as VolumeCreating, also when
// the node is down. Asking again for the same node changes nothing and returns
// the first request. It is ErrConflict if another node has the volume or was
// asked for it, and ErrNotFound without such a node. Operators only.
func (c *Client) CreateVolume(ctx context.Context, name, node string) (*VolumeRequest, error) {
	body, err := json.Marshal(map[string]string{"name": name, "node": node})
	if err != nil {
		return nil, err
	}
	var v VolumeRequest
	if err := c.do(ctx, http.MethodPost, "/api/"+APIVersion+"/volumes", nil, body, &v); err != nil {
		return nil, err
	}
	return &v, nil
}

func listOf[T any](ctx context.Context, c *Client, resource string) ([]T, error) {
	var list struct {
		Items []T `json:"items"`
	}
	if err := c.do(ctx, http.MethodGet, "/api/"+APIVersion+"/"+resource, nil, nil, &list); err != nil {
		return nil, err
	}
	return list.Items, nil
}
