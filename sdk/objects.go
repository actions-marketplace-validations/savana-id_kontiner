package sdk

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/url"
	"strconv"
	"time"
)

// Kind is a plugin kind: a document type a plugin registers, whose objects
// users list as Box members. See docs/plugin-kinds.md.
type Kind struct {
	Kind    string `json:"kind"`
	Group   string `json:"group"`
	Version string `json:"version"`
	// Owner is the plugin Box allowed to watch the kind's objects and
	// report their status.
	Owner     string          `json:"owner"`
	Schema    json.RawMessage `json:"schema,omitempty"`
	CreatedAt time.Time       `json:"createdAt"`
	UpdatedAt time.Time       `json:"updatedAt"`
}

// ObjectStatus is what the owning plugin last reported for an object.
type ObjectStatus struct {
	Status json.RawMessage `json:"status"`
	// ObservedRevision is the Box revision the status is about.
	ObservedRevision int64     `json:"observedRevision"`
	UpdatedAt        time.Time `json:"updatedAt"`
}

// Object is one object of a plugin kind.
type Object struct {
	Box        string          `json:"box"`
	Name       string          `json:"name"`
	Kind       string          `json:"kind"`
	APIVersion string          `json:"apiVersion"`
	Spec       json.RawMessage `json:"spec"`
	// Revision is the Box revision the spec comes from; report it as the
	// observed revision with the status.
	Revision int64         `json:"revision"`
	Status   *ObjectStatus `json:"status,omitempty"`
}

// DecodeSpec unmarshals the object's spec into v.
func (o Object) DecodeSpec(v any) error { return json.Unmarshal(o.Spec, v) }

// ObjectList is every object of a kind (that the caller may see) at
// Version.
type ObjectList struct {
	Kind string `json:"kind"`
	// Version changes when an object of the kind is added, changed, or
	// removed (not when a status is reported).
	Version int64    `json:"version"`
	Items   []Object `json:"items"`
	// Changed is false when a watch ended at its deadline with nothing new;
	// Items is still the full current list.
	Changed bool `json:"changed"`
}

// ListKinds returns every registered plugin kind.
func (c *Client) ListKinds(ctx context.Context) ([]Kind, error) {
	var reply struct {
		Items []Kind `json:"items"`
	}
	err := c.do(ctx, http.MethodGet, "/api/"+APIVersion+"/kinds", nil, nil, &reply)
	return reply.Items, err
}

// GetKind returns one plugin kind.
func (c *Client) GetKind(ctx context.Context, kind string) (*Kind, error) {
	var k Kind
	if err := c.do(ctx, http.MethodGet, "/api/"+APIVersion+"/kinds/"+url.PathEscape(kind), nil, nil, &k); err != nil {
		return nil, err
	}
	return &k, nil
}

// ListObjects returns the objects of kind; box, when not empty, keeps only
// that Box's.
func (c *Client) ListObjects(ctx context.Context, kind, box string) (*ObjectList, error) {
	q := url.Values{}
	if box != "" {
		q.Set("box", box)
	}
	return c.objects(ctx, kind, q)
}

// MaxWatch is the longest one WatchObjects call waits.
const MaxWatch = 25 * time.Second

// WatchObjects waits until the objects of kind differ from version since,
// then returns the full list. After wait (at most MaxWatch, and below the
// client's request timeout) it returns the current list with Changed
// false. A since of 0 returns at once.
func (c *Client) WatchObjects(ctx context.Context, kind string, since int64, wait time.Duration) (*ObjectList, error) {
	wait = min(wait, MaxWatch)
	if t := c.http.Timeout; t > 0 {
		wait = min(wait, t-5*time.Second)
	}
	if wait <= 0 {
		return nil, errors.New("sdk: WatchObjects needs a positive wait, and a client timeout above 5s")
	}
	q := url.Values{"since": {strconv.FormatInt(since, 10)}, "wait": {wait.String()}}
	return c.objects(ctx, kind, q)
}

func (c *Client) objects(ctx context.Context, kind string, q url.Values) (*ObjectList, error) {
	path := "/api/" + APIVersion + "/kinds/" + url.PathEscape(kind) + "/objects"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	var list ObjectList
	if err := c.do(ctx, http.MethodGet, path, nil, nil, &list); err != nil {
		return nil, err
	}
	return &list, nil
}

// Watch calls fn with the full list of kind's objects: once at the start,
// after every change, and at least every MaxWatch as a resync, so fn can
// simply make the world match the list it is given. It retries API errors
// with a growing pause (up to 30s) and returns when ctx ends or fn returns
// an error.
func (c *Client) Watch(ctx context.Context, kind string, fn func(*ObjectList) error) error {
	var since int64
	pause := time.Second
	for {
		list, err := c.WatchObjects(ctx, kind, since, MaxWatch)
		if err == nil {
			pause = time.Second
			since = list.Version
			if err := fn(list); err != nil {
				return err
			}
			continue
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(pause):
		}
		pause = min(2*pause, 30*time.Second)
	}
}

// SetObjectStatus reports the status of one object: status is marshalled
// to a JSON object (at most 16 KiB); observedRevision is the Object's
// Revision it is about. Only the plugin that owns the kind may call it.
func (c *Client) SetObjectStatus(ctx context.Context, kind, box, name string, status any, observedRevision int64) error {
	raw, err := json.Marshal(status)
	if err != nil {
		return err
	}
	body, err := json.Marshal(struct {
		Status           json.RawMessage `json:"status"`
		ObservedRevision int64           `json:"observedRevision"`
	}{raw, observedRevision})
	if err != nil {
		return err
	}
	path := "/api/" + APIVersion + "/kinds/" + url.PathEscape(kind) + "/objects/" + url.PathEscape(box) + "/" + url.PathEscape(name) + "/status"
	return c.do(ctx, http.MethodPut, path, http.Header{"Content-Type": {"application/json"}}, body, nil)
}
