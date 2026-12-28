package master

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"sort"
	"time"

	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/operation"
)

// A plugin that provides kinds is registered with the master (plugins/NAME)
// so the master can run its per-Box agent: the workload NAME-agent, added to
// every Box that has at least one object of the plugin's kinds. Its central
// operator, if any, is an ordinary plugin Box the installer applies.

// PluginDef is a registered plugin that provides kinds.
type PluginDef struct {
	Name    string   `json:"name"`
	Box     string   `json:"box"` // the plugin's Box, owner of its kinds
	Version string   `json:"version"`
	Kinds   []string `json:"kinds"`
	// Agent is the per-Box agent's workload; nil for a plugin without one.
	Agent     *manifest.WorkloadSpec `json:"agent,omitempty"`
	UpdatedAt time.Time              `json:"updatedAt"`
}

// AgentName is the workload name of a plugin's per-Box agent.
func AgentName(plugin string) string { return plugin + "-agent" }

// PluginsCaller is the identity recorded on revisions the master makes to
// add, update, or remove plugin agents.
const PluginsCaller = "system:plugins"

func pluginKey(name string) string { return "plugins/" + name }

// RegisterPlugin creates or updates a plugin. Its kinds must be registered
// with def.Box as owner; the agent must be a single-instance workload
// without volumes or Secrets. Boxes are brought in line by SyncAgents.
func (m *Master) RegisterPlugin(def PluginDef, now time.Time) (PluginDef, error) {
	switch {
	case !manifest.ValidName(def.Name) || !manifest.ValidName(AgentName(def.Name)):
		return PluginDef{}, fmt.Errorf("%w: plugin name %q must be a short lowercase DNS label", ErrInvalidKind, def.Name)
	case !PluginBox(def.Box) || !manifest.ValidName(def.Box):
		return PluginDef{}, fmt.Errorf("%w: plugin Box %q must be plugin-...", ErrInvalidKind, def.Box)
	case len(def.Kinds) == 0:
		return PluginDef{}, fmt.Errorf("%w: a plugin registers at least one kind", ErrInvalidKind)
	}
	others, err := m.ListPlugins()
	if err != nil {
		return PluginDef{}, err
	}
	for _, k := range def.Kinds {
		kd, err := m.GetKind(k)
		if err != nil {
			return PluginDef{}, fmt.Errorf("%w: kind %s is not registered", ErrInvalidKind, k)
		}
		if kd.Owner != def.Box {
			return PluginDef{}, fmt.Errorf("%w: kind %s is owned by %s, not %s", ErrKindInUse, k, kd.Owner, def.Box)
		}
		for _, o := range others {
			if o.Name != def.Name && slices.Contains(o.Kinds, k) {
				return PluginDef{}, fmt.Errorf("%w: kind %s belongs to plugin %s", ErrKindInUse, k, o.Name)
			}
		}
	}
	if def.Agent != nil {
		if err := checkAgent(def.Name, *def.Agent); err != nil {
			return PluginDef{}, err
		}
		// A Box's own workload must not already have the agent's name.
		boxes, err := m.KV.List("boxes/")
		if err != nil {
			return PluginDef{}, err
		}
		name := AgentName(def.Name)
		for _, it := range boxes {
			var rec BoxRecord
			if err := json.Unmarshal(it.Value, &rec); err != nil {
				return PluginDef{}, err
			}
			for _, w := range rec.Bundle.WithoutAgents().Workloads {
				if w.Name == name {
					return PluginDef{}, fmt.Errorf("%w: Box %s has its own workload %s, the name of the plugin's agent", ErrKindInUse, rec.Name, name)
				}
			}
		}
	}
	def.Kinds = slices.Sorted(slices.Values(def.Kinds))
	def.UpdatedAt = now.UTC()
	raw, _ := json.Marshal(def)
	if _, err := m.KV.Put(pluginKey(def.Name), raw, -1); err != nil {
		return PluginDef{}, err
	}
	return def, nil
}

func checkAgent(plugin string, s manifest.WorkloadSpec) error {
	sc, scales := s.Autoscale()
	switch {
	case s.Replicas != 1 || scales || sc.Mode == "verticalRecommend":
		return fmt.Errorf("%w: the agent runs one replica with scaling mode manual", ErrInvalidKind)
	case len(s.Volumes) > 0 || len(s.Secrets) > 0 || len(s.SecretEnvFrom) > 0:
		return fmt.Errorf("%w: the agent cannot have volumes or Secrets yet", ErrInvalidKind)
	}
	name := AgentName(plugin)
	b := &manifest.Bundle{Box: "agent-check", Members: []manifest.Member{{Kind: "Workload", Name: name}},
		Workloads: []manifest.Named[manifest.WorkloadSpec]{{Name: name, Spec: s}}}
	if err := manifest.Validate(b); err != nil {
		return fmt.Errorf("%w: agent: %v", ErrInvalidKind, err)
	}
	return nil
}

// GetPlugin returns a registered plugin.
func (m *Master) GetPlugin(name string) (PluginDef, error) {
	it, err := m.KV.Get(pluginKey(name))
	if err != nil {
		return PluginDef{}, fmt.Errorf("plugin %s: %w", name, err)
	}
	var def PluginDef
	err = json.Unmarshal(it.Value, &def)
	return def, err
}

// ListPlugins returns the registered plugins by name.
func (m *Master) ListPlugins() ([]PluginDef, error) {
	items, err := m.KV.List("plugins/")
	if err != nil {
		return nil, err
	}
	out := make([]PluginDef, 0, len(items))
	for _, it := range items {
		var def PluginDef
		if err := json.Unmarshal(it.Value, &def); err != nil {
			return nil, err
		}
		out = append(out, def)
	}
	sort.Slice(out, func(i, j int) bool { return out[i].Name < out[j].Name })
	return out, nil
}

// DeletePlugin removes a plugin no object of its kinds uses; its agents are
// then removed from the Boxes by SyncAgents (there are none left to remove
// once no object exists, but a Box may still list one until its next pass).
func (m *Master) DeletePlugin(name string) error {
	def, err := m.GetPlugin(name)
	if err != nil {
		return err
	}
	for _, k := range def.Kinds {
		objs, err := m.objectsOf(k)
		if err != nil {
			return err
		}
		if len(objs) > 0 {
			return fmt.Errorf("%w: %d object(s) of kind %s exist, first in Box %s", ErrKindInUse, len(objs), k, objs[0].Box)
		}
	}
	return m.KV.Delete(pluginKey(name), -1)
}

// checkAgentNames refuses a manifest whose own workload takes the name of a
// registered plugin's agent.
func (m *Master) checkAgentNames(b *manifest.Bundle) error {
	plugins, err := m.ListPlugins()
	if err != nil {
		return err
	}
	var problems []string
	user := b.WithoutAgents()
	for _, p := range plugins {
		name := AgentName(p.Name)
		for _, mem := range user.Members {
			if mem.Name == name && mem.Kind == "Workload" {
				problems = append(problems, fmt.Sprintf("Box %q: workload name %s is reserved for the agent of plugin %s", b.Box, name, p.Name))
			}
		}
	}
	if len(problems) > 0 {
		return &manifest.Error{Problems: problems}
	}
	return nil
}

// withAgents returns b as its manifest declared it plus the agent of each
// registered plugin with an agent whose kinds b has objects of.
func (m *Master) withAgents(b *manifest.Bundle) (*manifest.Bundle, error) {
	out := b.WithoutAgents()
	if len(out.Objects) == 0 {
		return out, nil
	}
	plugins, err := m.ListPlugins()
	if err != nil {
		return nil, err
	}
	used := map[string]bool{}
	for _, o := range out.Objects {
		used[o.Kind] = true
	}
	out.Members = slices.Clone(out.Members)
	out.Workloads = slices.Clone(out.Workloads)
	for _, p := range plugins {
		if p.Agent == nil || !slices.ContainsFunc(p.Kinds, func(k string) bool { return used[k] }) {
			continue
		}
		name := AgentName(p.Name)
		spec := *p.Agent
		spec.Env = slices.DeleteFunc(slices.Clone(spec.Env), func(e manifest.EnvVar) bool {
			return e.Name == "KONTINER_BOX" || e.Name == "KONTINER_PLUGIN"
		})
		spec.Env = append(spec.Env, manifest.EnvVar{Name: "KONTINER_BOX", Value: b.Box}, manifest.EnvVar{Name: "KONTINER_PLUGIN", Value: p.Name})
		out.Members = append(out.Members, manifest.Member{Kind: "Workload", Name: name})
		out.Workloads = append(out.Workloads, manifest.Named[manifest.WorkloadSpec]{Name: name, Spec: spec})
		out.Agents = append(out.Agents, manifest.AgentRef{Plugin: p.Name, Workload: name})
	}
	return out, nil
}

// SyncAgents records a new revision of every Box whose agents no longer
// match the registered plugins (a plugin was registered, upgraded, or
// removed). A Box with an operation in progress is left for a later pass.
func (m *Master) SyncAgents() error {
	records, err := m.KV.List("boxes/")
	if err != nil {
		return err
	}
	open, err := m.OpenBoxes()
	if err != nil {
		return err
	}
	var errs []error
	for _, it := range records {
		var rec BoxRecord
		if err := json.Unmarshal(it.Value, &rec); err != nil {
			return err
		}
		if slices.Contains(open, rec.Name) {
			continue
		}
		want, err := m.withAgents(&rec.Bundle)
		if err != nil {
			return err
		}
		sum, _, err := digest(want)
		if err != nil || sum == rec.Digest {
			continue
		}
		key := sha256.Sum256([]byte(fmt.Sprintf("%s\x00%d\x00%s", rec.Name, rec.Revision, sum)))
		b := rec.Bundle
		_, err = m.applyBox(&b, "agents-"+hex.EncodeToString(key[:16]), PluginsCaller, false, origin{action: ActionChange})
		if err != nil && !errors.Is(err, operation.ErrTargetBusy) {
			errs = append(errs, fmt.Errorf("Box %s agents: %w", rec.Name, err))
		}
	}
	return errors.Join(errs...)
}

// agentPlugin returns the plugin whose agent the assignment is, when it is
// a current instance of that agent in its Box.
func (rec BoxRecord) agentPlugin(a Assignment) (string, bool) {
	plugin, ok := rec.Bundle.Agent(a.Workload)
	return plugin, ok && rec.Name == a.Box && a.APIAccess && rec.current(a)
}

// CurrentAgentAssignment reports the plugin whose per-Box agent a is, when
// a is a current instance of it.
func (rec BoxRecord) CurrentAgentAssignment(a Assignment) (string, bool) { return rec.agentPlugin(a) }

// apiAccessFor reports whether instances of a workload get an API identity:
// every workload of a plugin Box with API access, and a plugin's agent.
func (rec BoxRecord) apiAccessFor(workload string) bool {
	if rec.Bundle.APIAccess != nil {
		return true
	}
	_, ok := rec.Bundle.Agent(workload)
	return ok
}
