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

// ConfigSummary is a Config of a Box, without its values.
type ConfigSummary struct {
	Box string `json:"box"`
	BoxConfigMetadata
}

// ListConfigs returns the Configs of every Box, with their keys but not
// their values.
func (c *Client) ListConfigs(ctx context.Context) ([]ConfigSummary, error) {
	return listOf[ConfigSummary](ctx, c, "configs")
}

// GetConfig returns a Config with its values.
func (c *Client) GetConfig(ctx context.Context, box, name string) (*BoxConfig, error) {
	var cfg BoxConfig
	if err := c.do(ctx, http.MethodGet, configURL(box, name), nil, nil, &cfg); err != nil {
		return nil, err
	}
	return &cfg, nil
}

// ConfigChange is what SetConfig did.
type ConfigChange struct {
	Config BoxConfigMetadata `json:"config"`
	// Workloads are those of the Box that use the Config.
	Workloads []string `json:"workloads,omitempty"`
	// Rollout is the operation that gives them the new contents; follow it
	// with WaitOperation. It is nil when no workload uses the Config, and
	// when Warning says that the rollout comes later.
	Rollout *Result `json:"rollout,omitempty"`
	Warning string  `json:"warning,omitempty"`
}

// SetConfig replaces every key of a Config, or makes it, and rolls out the
// workloads using it. It is ErrConflict for a Config that a plugin syncs.
func (c *Client) SetConfig(ctx context.Context, box, name string, data map[string]string) (*ConfigChange, error) {
	body, err := json.Marshal(BoxConfigUpdate{Data: data})
	if err != nil {
		return nil, err
	}
	var ch ConfigChange
	h := http.Header{"Content-Type": {"application/json"}}
	if err := c.do(ctx, http.MethodPut, configURL(box, name), h, body, &ch); err != nil {
		return nil, err
	}
	return &ch, nil
}

// DeleteConfig deletes a Config. It is ErrConflict while a workload uses it,
// and no error when there is none.
func (c *Client) DeleteConfig(ctx context.Context, box, name string) error {
	return c.do(ctx, http.MethodDelete, configURL(box, name), nil, nil, nil)
}

func configURL(box, name string) string {
	return "/api/v1/boxes/" + url.PathEscape(box) + "/configs/" + url.PathEscape(name)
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
	err = c.do(ctx, http.MethodPut, configURL(box, name), h, body, &reply)
	return reply.Config, err
}
