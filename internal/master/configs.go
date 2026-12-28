package master

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"path"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/store"
	"github.com/savana-id/kontiner/sdk"
)

// Configs are a Box's plain-text configuration, stored in the clear (use a
// Secret for anything sensitive). Workloads mount them (spec.configs) or
// take them as env (spec.configEnvFrom). When the master records a revision
// it copies their contents into each workload's spec (ConfigFiles,
// ConfigEnv), so a revision pins the contents and an edit changes the spec,
// which rolls the workload out like any other change.

const configsPrefix = "configs/"

// Limits on one Config.
const (
	MaxConfigKeys  = 64
	MaxConfigBytes = 128 << 10
)

// ErrConfigInUse means a Config to delete is still used by a workload.
var ErrConfigInUse = errors.New("Config is in use")

// ErrStaleConfig means a Config is not at the version that a change was for.
var ErrStaleConfig = errors.New("the Config has changed since it was read")

// configVersion names one stored state of a Config. The time is in it
// because restoring a snapshot also takes the store's revision back.
func configVersion(c sdk.BoxConfig, rev int64) string {
	return fmt.Sprintf("%d-%x", rev, c.UpdatedAt.UnixNano())
}

func configKey(box, name string) string { return configsPrefix + box + "/" + name }

// ValidateConfig checks one Config's keys (file names and, for
// configEnvFrom, env names) and size.
func ValidateConfig(u sdk.BoxConfigUpdate) error {
	if len(u.Data) == 0 || len(u.Data) > MaxConfigKeys {
		return fmt.Errorf("a Config holds 1 to %d keys", MaxConfigKeys)
	}
	total := 0
	for k, v := range u.Data {
		if !secretKeyRE.MatchString(k) {
			return fmt.Errorf("invalid Config key %q: letters, digits, _, ., and -, not starting with . or -; at most 128", k)
		}
		total += len(k) + len(v)
	}
	if total > MaxConfigBytes {
		return fmt.Errorf("Config is %d bytes; at most %d", total, MaxConfigBytes)
	}
	return nil
}

// storedConfig is a Config record. Writer is the Box identity of the plugin
// that syncs it (an ExternalConfig); "" for one set with kt config.
type storedConfig struct {
	sdk.BoxConfig
	Writer string `json:"writer,omitempty"`
}

func (m *Master) getConfig(box, name string) (sdk.BoxConfig, int64, error) {
	c, rev, err := m.getStoredConfig(box, name)
	return c.BoxConfig, rev, err
}

func (m *Master) getStoredConfig(box, name string) (storedConfig, int64, error) {
	it, err := m.KV.Get(configKey(box, name))
	if err != nil {
		return storedConfig{}, 0, err
	}
	var c storedConfig
	err = json.Unmarshal(it.Value, &c)
	return c, it.Revision, err
}

// GetConfig returns one Config with its values.
func (m *Master) GetConfig(box, name string) (sdk.BoxConfig, error) {
	c, rev, err := m.getConfig(box, name)
	if errors.Is(err, store.ErrNotFound) {
		return c, fmt.Errorf("Config %s in box %s: %w", name, box, err)
	}
	c.Version = configVersion(c, rev)
	return c, err
}

// ConfigSummary is one Config of a Box, without values.
type ConfigSummary struct {
	Box string `json:"box"`
	sdk.BoxConfigMetadata
}

// ConfigMeta describes c without its values.
func ConfigMeta(c sdk.BoxConfig) sdk.BoxConfigMetadata {
	return sdk.BoxConfigMetadata{Name: c.Name, Keys: slices.Sorted(maps.Keys(c.Data)), Source: c.Source, SourceVersion: c.SourceVersion, UpdatedAt: c.UpdatedAt, Version: c.Version}
}

// ListAllConfigs lists every Config of every Box.
func (m *Master) ListAllConfigs() ([]ConfigSummary, error) {
	items, err := m.KV.List(configsPrefix)
	if err != nil {
		return nil, err
	}
	out := make([]ConfigSummary, 0, len(items))
	for key, item := range items {
		box, _, ok := strings.Cut(strings.TrimPrefix(key, configsPrefix), "/")
		if !ok || !manifest.ValidName(box) {
			return nil, errors.New("invalid stored Config Box")
		}
		var c sdk.BoxConfig
		if err = json.Unmarshal(item.Value, &c); err != nil {
			return nil, err
		}
		c.Version = configVersion(c, item.Revision)
		out = append(out, ConfigSummary{Box: box, BoxConfigMetadata: ConfigMeta(c)})
	}
	sort.Slice(out, func(i, j int) bool {
		if out[i].Box != out[j].Box {
			return out[i].Box < out[j].Box
		}
		return out[i].Name < out[j].Name
	})
	return out, nil
}

// configUsers returns the workloads of b that use Config name.
func configUsers(b *manifest.Bundle, name string) []string {
	var out []string
	for _, w := range b.Workloads {
		for _, c := range w.Spec.Configs {
			if c.Ref == name {
				out = append(out, w.Name)
				break
			}
		}
		for _, c := range w.Spec.ConfigEnvFrom {
			if c.Ref == name && !slices.Contains(out, w.Name) {
				out = append(out, w.Name)
			}
		}
	}
	return out
}

// withConfigs returns b with each workload's ConfigFiles and ConfigEnv set
// from the Configs stored now (override, if set, stands for the stored
// Config of its name). It returns b itself when no workload uses or holds
// any Config, and a *manifest.Error when a Config is missing or its
// contents do not fit the workload.
func (m *Master) withConfigs(b *manifest.Bundle, override *sdk.BoxConfig) (*manifest.Bundle, error) {
	uses := false
	for _, w := range b.Workloads {
		s := w.Spec
		if len(s.Configs)+len(s.ConfigEnvFrom)+len(s.ConfigFiles)+len(s.ConfigEnv) > 0 {
			uses = true
		}
	}
	if !uses {
		return b, nil
	}
	c := *b
	c.Workloads = slices.Clone(b.Workloads)
	cache := map[string]*sdk.BoxConfig{}
	if override != nil {
		cache[override.Name] = override
	}
	external := map[string]bool{}
	for _, e := range b.ExternalConfigs {
		external[e.Name] = true
	}
	var problems []string
	load := func(workload, name string) *sdk.BoxConfig {
		if cfg, ok := cache[name]; ok {
			return cfg
		}
		cfg, _, err := m.getConfig(b.Box, name)
		if err != nil {
			if errors.Is(err, store.ErrNotFound) && external[name] {
				// Not synced from Vault yet: the first sync rolls the
				// workload out with it.
			} else if errors.Is(err, store.ErrNotFound) {
				problems = append(problems, fmt.Sprintf("Workload %q: Config %q does not exist in box %s (create it with kt config set %s %s)", workload, name, b.Box, b.Box, name))
			} else {
				problems = append(problems, fmt.Sprintf("Workload %q: Config %q: %v", workload, name, err))
			}
			cache[name] = nil
			return nil
		}
		cache[name] = &cfg
		return &cfg
	}
	for i, w := range c.Workloads {
		s := w.Spec
		s.ConfigFiles, s.ConfigEnv = nil, nil
		for _, ref := range s.Configs {
			if cfg := load(w.Name, ref.Ref); cfg != nil {
				for _, k := range slices.Sorted(maps.Keys(cfg.Data)) {
					s.ConfigFiles = append(s.ConfigFiles, manifest.File{Path: path.Join(ref.MountPath, k), Content: cfg.Data[k]})
				}
			}
		}
		for _, ref := range s.ConfigEnvFrom {
			if cfg := load(w.Name, ref.Ref); cfg != nil {
				for _, k := range slices.Sorted(maps.Keys(cfg.Data)) {
					s.ConfigEnv = append(s.ConfigEnv, manifest.EnvVar{Name: k, Value: cfg.Data[k]})
				}
			}
		}
		c.Workloads[i].Spec = s
	}
	if len(problems) > 0 {
		return nil, &manifest.Error{Problems: problems}
	}
	if err := manifest.Validate(&c); err != nil {
		return nil, err
	}
	return &c, nil
}

// ConfigApplied is the outcome of PutConfig.
type ConfigApplied struct {
	Config sdk.BoxConfigMetadata
	// Users are the workloads of the Box that use the Config.
	Users []string
	Refresh
}

// ErrConfigManaged means a Config is synced by a plugin (an
// ExternalConfig): change it at its source.
var ErrConfigManaged = errors.New("Config is synced from Vault: change it there")

// PutConfig stores a Config and rolls out every workload of the Box that
// uses it, as a new revision with the new contents (the workloads' rollout
// settings apply). A change that does not fit a workload using the Config
// is rejected before it is stored. writer is the Box identity of a plugin
// syncing an ExternalConfig (u carries its source version), "" for kt
// config; neither may overwrite a Config the other manages. With
// u.IfVersion it fails with ErrStaleConfig, and nothing changes, unless the
// Config is at that version ("": there is none) or has these contents already.
func (m *Master) PutConfig(box, name, writer, caller string, u sdk.BoxConfigUpdate) (ConfigApplied, error) {
	if !manifest.ValidName(box) || !manifest.ValidName(name) {
		return ConfigApplied{}, errors.New("invalid Config name")
	}
	if err := ValidateConfig(u); err != nil {
		return ConfigApplied{}, err
	}
	if (writer == "") != (u.Source == "") || (u.Source == "") != (u.SourceVersion == 0) {
		return ConfigApplied{}, errors.New("source and source version are set by a syncing plugin only, and together")
	}
	cfg := storedConfig{BoxConfig: sdk.BoxConfig{Name: name, Data: u.Data, Source: u.Source, SourceVersion: u.SourceVersion, UpdatedAt: time.Now().UTC()}, Writer: writer}
	rec, err := m.GetBox(box)
	hasBox := err == nil
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return ConfigApplied{}, err
	}
	var out ConfigApplied
	if hasBox {
		out.Users = configUsers(&rec.Bundle, name)
		if len(out.Users) > 0 {
			if _, err := m.withConfigs(&rec.Bundle, &cfg.BoxConfig); err != nil {
				return ConfigApplied{}, err
			}
		}
	}
	for attempt := 0; ; attempt++ {
		cur, rev, err := m.getStoredConfig(box, name)
		if err != nil && !errors.Is(err, store.ErrNotFound) {
			return ConfigApplied{}, err
		}
		at := ""
		if err == nil {
			at = configVersion(cur.BoxConfig, rev)
		}
		if err == nil && cur.Writer != "" && writer == "" {
			return ConfigApplied{}, fmt.Errorf("%w (%s)", ErrConfigManaged, cur.Writer)
		}
		// With the same contents no change gets lost, so a call that is sent
		// again after a lost reply succeeds.
		same := err == nil && maps.Equal(cur.Data, cfg.Data) && cur.Source == cfg.Source
		if u.IfVersion != nil && *u.IfVersion != at && !same {
			return ConfigApplied{}, ErrStaleConfig
		}
		if err == nil {
			switch {
			case writer != "" && cur.Writer != writer:
				return ConfigApplied{}, fmt.Errorf("Config is managed by another writer: %w", store.ErrConflict)
			case writer != "" && cur.Source == u.Source && cur.SourceVersion >= u.SourceVersion, same:
				cfg = cur // unchanged: keep it as stored
			}
			if cfg.UpdatedAt.Equal(cur.UpdatedAt) {
				cfg.Version = at
				break
			}
		}
		body, err := json.Marshal(cfg)
		if err != nil {
			return ConfigApplied{}, err
		}
		if rev, err = m.KV.Put(configKey(box, name), body, rev); errors.Is(err, store.ErrConflict) && attempt < 3 {
			continue
		} else if err != nil {
			return ConfigApplied{}, err
		}
		cfg.Version = configVersion(cfg.BoxConfig, rev)
		break
	}
	out.Config = ConfigMeta(cfg.BoxConfig)
	if len(out.Users) == 0 {
		return out, nil
	}
	// Setting the same values again after a Busy answer rolls out too.
	out.Refresh, err = m.RefreshBox(box, caller)
	return out, err
}

// DeleteConfig deletes a Config that no workload of its Box uses.
func (m *Master) DeleteConfig(box, name string) error {
	return m.deleteConfig(box, name, nil)
}

// DeleteConfigAt is DeleteConfig for a Config at this version only: it fails
// with ErrStaleConfig at another one, and with store.ErrNotFound without any.
func (m *Master) DeleteConfigAt(box, name, version string) error {
	return m.deleteConfig(box, name, &version)
}

func (m *Master) deleteConfig(box, name string, version *string) error {
	rec, err := m.GetBox(box)
	if err != nil && !errors.Is(err, store.ErrNotFound) {
		return err
	}
	if err == nil {
		if users := configUsers(&rec.Bundle, name); len(users) > 0 {
			return fmt.Errorf("%w: workload %s of box %s uses Config %s; remove it from the manifest first", ErrConfigInUse, strings.Join(users, ", "), box, name)
		}
	}
	if version == nil {
		return m.KV.Delete(configKey(box, name), 0)
	}
	cur, rev, err := m.getConfig(box, name)
	if err != nil {
		return err
	}
	if configVersion(cur, rev) != *version {
		return ErrStaleConfig
	}
	if err = m.KV.Delete(configKey(box, name), rev); errors.Is(err, store.ErrConflict) {
		return ErrStaleConfig
	}
	return err
}
