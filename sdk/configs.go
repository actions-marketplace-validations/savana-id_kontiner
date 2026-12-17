package sdk

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"time"
)

// BoxConfig is a Box's plain-text configuration: each key is mounted as a file
// (workload spec.configs) or set as an environment variable
// (spec.configEnvFrom). Unlike a Secret it can be read back and edited, and
// a change rolls out every workload of the Box that uses it.
type BoxConfig struct {
	Name string            `json:"name"`
	Data map[string]string `json:"data"`
	// Source and SourceVersion identify the external version a plugin
	// synced (an ExternalConfig); empty for a Config set with kt config.
	Source        string    `json:"source,omitempty"`
	SourceVersion uint64    `json:"sourceVersion,omitempty"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

// BoxConfigMetadata describes a Config without its values.
type BoxConfigMetadata struct {
	Name          string    `json:"name"`
	Keys          []string  `json:"keys"`
	Source        string    `json:"source,omitempty"`
	SourceVersion uint64    `json:"sourceVersion,omitempty"`
	UpdatedAt     time.Time `json:"updatedAt"`
}

// BoxConfigUpdate replaces every key of one Config. Source and
// SourceVersion are for a plugin syncing an ExternalConfig: an update not
// newer than the stored one is ignored.
type BoxConfigUpdate struct {
	Data          map[string]string `json:"data"`
	Source        string            `json:"source,omitempty"`
	SourceVersion uint64            `json:"sourceVersion,omitempty"`
}

// ConfigBinding is an ExternalConfig declared in the target Box.
type ConfigBinding struct {
	Name      string             `json:"name"`
	VaultPath string             `json:"vaultPath"`
	Current   *BoxConfigMetadata `json:"current,omitempty"`
}

// ConfigBindings lists the ExternalConfigs of a Box, for a sync plugin.
func (c *Client) ConfigBindings(ctx context.Context, box string) ([]ConfigBinding, error) {
	var reply struct {
		Items []ConfigBinding `json:"items"`
	}
	err := c.do(ctx, http.MethodGet, "/api/v1/boxes/"+url.PathEscape(box)+"/config-bindings", nil, nil, &reply)
	return reply.Items, err
}

// PutConfig replaces a Config; the workloads using it are rolled out.
func (c *Client) PutConfig(ctx context.Context, box, name string, update BoxConfigUpdate) (BoxConfigMetadata, error) {
	var reply struct {
		Config BoxConfigMetadata `json:"config"`
	}
	body, err := json.Marshal(update)
	if err != nil {
		return reply.Config, err
	}
	h := http.Header{"Content-Type": {"application/json"}}
	err = c.do(ctx, http.MethodPut, "/api/v1/boxes/"+url.PathEscape(box)+"/configs/"+url.PathEscape(name), h, body, &reply)
	return reply.Config, err
}
