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
	// Version names this state of the Config, for SetConfigAt and
	// DeleteConfigAt. It is empty from a master too old for them.
	Version string `json:"version,omitempty"`
}

// BoxConfigMetadata describes a Config without its values.
type BoxConfigMetadata struct {
	Name          string    `json:"name"`
	Keys          []string  `json:"keys"`
	Source        string    `json:"source,omitempty"`
	SourceVersion uint64    `json:"sourceVersion,omitempty"`
	UpdatedAt     time.Time `json:"updatedAt"`
	// Version names this state of the Config, for SetConfigAt and
	// DeleteConfigAt. It is empty from a master too old for them.
	Version string `json:"version,omitempty"`
}

// BoxConfigUpdate replaces every key of one Config. Source and
// SourceVersion are for a plugin syncing an ExternalConfig: an update not
// newer than the stored one is ignored.
type BoxConfigUpdate struct {
	Data          map[string]string `json:"data"`
	Source        string            `json:"source,omitempty"`
	SourceVersion uint64            `json:"sourceVersion,omitempty"`
	// IfVersion, if set, makes the update fail with ErrPrecondition unless
	// the Config is at this version, or with "" unless there is none. It is
	// no error when the Config has these contents already.
	IfVersion *string `json:"ifVersion,omitempty"`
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
	return c.setConfig(ctx, box, name, BoxConfigUpdate{Data: data})
}

// SetConfigAt is SetConfig for a Config that is still at this version, as
// GetConfig gave it, or with "" for one that does not exist yet. Otherwise it
// is ErrPrecondition and nothing changes: read the Config again. It is no
// error when the Config has these contents already. A master too old for it is
// ErrIncompatible, and nothing changes either.
func (c *Client) SetConfigAt(ctx context.Context, box, name, version string, data map[string]string) (*ConfigChange, error) {
	return c.setConfig(ctx, box, name, BoxConfigUpdate{Data: data, IfVersion: &version})
}

func (c *Client) setConfig(ctx context.Context, box, name string, u BoxConfigUpdate) (*ConfigChange, error) {
	body, err := json.Marshal(u)
	if err != nil {
		return nil, err
	}
	var ch ConfigChange
	h := http.Header{"Content-Type": {"application/json"}}
	err = c.do(ctx, http.MethodPut, configURL(box, name), h, body, &ch)
	var e *APIError
	if u.IfVersion != nil && errors.As(err, &e) && e.Code == "invalid" && strings.Contains(e.Message, `unknown field "ifVersion"`) {
		return nil, errOldConfigs
	}
	if err != nil {
		return nil, err
	}
	return &ch, nil
}

var errOldConfigs = fmt.Errorf("%w: this master cannot change a Config only if it is still the same; upgrade it", ErrIncompatible)

// DeleteConfig deletes a Config. It is ErrConflict while a workload uses it,
// and no error when there is none.
func (c *Client) DeleteConfig(ctx context.Context, box, name string) error {
	return c.do(ctx, http.MethodDelete, configURL(box, name), nil, nil, nil)
}

// DeleteConfigAt is DeleteConfig for a Config that is still at this version,
// as GetConfig gave it. At another version it is ErrPrecondition and nothing
// changes. A master too old for it is ErrIncompatible.
func (c *Client) DeleteConfigAt(ctx context.Context, box, name, version string) error {
	if version == "" {
		return errOldConfigs // GetConfig always gives one otherwise
	}
	err := c.do(ctx, http.MethodDelete, configURL(box, name)+"/versions/"+url.PathEscape(version), nil, nil, nil)
	var e *APIError
	if errors.As(err, &e) && e.Status == http.StatusNotFound { // the route
		return errOldConfigs
	}
	return err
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
