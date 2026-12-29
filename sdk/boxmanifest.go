package sdk

import (
	"context"
	"errors"
	"fmt"
	"net/http"
	"net/url"
)

// BoxManifest is a Box's desired revision as a manifest, in YAML.
type BoxManifest struct {
	Box      string `json:"box"`
	Revision int64  `json:"revision"`
	Manifest string `json:"manifest"`
}

// GetManifest returns the manifest of a Box: applying it, with
// ApplyOptions.IfRevision set to its Revision, changes nothing. The master
// writes it from what it keeps, so the comments and the layout of the file
// that was applied are gone. It has the values of env and files; of Secrets
// and Configs only the references. ErrConflict when the master cannot write
// the Box as a manifest without losing something.
func (c *Client) GetManifest(ctx context.Context, box string) (*BoxManifest, error) {
	var m BoxManifest
	err := c.do(ctx, http.MethodGet, "/api/"+APIVersion+"/boxes/"+url.PathEscape(box)+"/manifest", nil, nil, &m)
	var e *APIError
	if errors.As(err, &e) && e.Code == "unknown" && e.Status == http.StatusNotFound { // the route
		return nil, fmt.Errorf("%w: this master cannot give the manifest of a Box; upgrade it", ErrIncompatible)
	}
	if err != nil {
		return nil, err
	}
	return &m, nil
}
