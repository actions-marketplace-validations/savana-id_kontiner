package manifest

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"

	"go.yaml.in/yaml/v3"
)

// ErrNotRenderable means that Render's result would not say the same as the
// Bundle.
var ErrNotRenderable = errors.New("cannot be written as a manifest without losing something")

// Render writes b as a manifest that Parse reads back as the same Bundle. What
// the master adds is left out: plugin agents, the contents of Configs, and the
// fingerprints of Secrets. Comments and the order of kinds of the manifest that
// b came from are not known any more.
func Render(b *Bundle) ([]byte, error) {
	b = b.WithoutAgents()
	var out bytes.Buffer
	enc := yaml.NewEncoder(&out)
	enc.SetIndent(2)
	var failed error
	write := func(apiVersion, kind, name string, spec any) {
		if failed != nil {
			return
		}
		var n yaml.Node
		if failed = n.Encode(spec); failed != nil {
			return
		}
		dropEmptyScaling(&n)
		failed = enc.Encode(struct {
			APIVersion string     `yaml:"apiVersion"`
			Kind       string     `yaml:"kind"`
			Metadata   Meta       `yaml:"metadata"`
			Spec       *yaml.Node `yaml:"spec"`
		}{apiVersion, kind, Meta{name}, &n})
	}
	write(APIVersion, "Box", b.Box, BoxSpec{Members: b.Members, APIAccess: b.APIAccess})
	for _, x := range b.Workloads {
		write(APIVersion, "Workload", x.Name, x.Spec)
	}
	for _, x := range b.CronJobs {
		write(APIVersion, "CronJob", x.Name, x.Spec)
	}
	for _, x := range b.Services {
		write(APIVersion, "Service", x.Name, x.Spec)
	}
	for _, x := range b.Ingresses {
		write(APIVersion, "Ingress", x.Name, x.Spec)
	}
	for _, x := range b.ExternalSecrets {
		write(APIVersion, "ExternalSecret", x.Name, x.Spec)
	}
	for _, x := range b.ExternalConfigs {
		write(APIVersion, "ExternalConfig", x.Name, x.Spec)
	}
	for _, x := range b.Objects {
		// JSON is YAML, and this way a number stays as it was written.
		var doc yaml.Node
		if err := yaml.Unmarshal(x.Spec, &doc); err != nil {
			return nil, err
		}
		if len(doc.Content) != 1 {
			return nil, fmt.Errorf("%s %s: %w", x.Kind, x.Name, ErrNotRenderable)
		}
		blockStyle(doc.Content[0])
		write(x.APIVersion, x.Kind, x.Name, doc.Content[0])
	}
	if failed != nil {
		return nil, failed
	}
	if err := enc.Close(); err != nil {
		return nil, err
	}
	again, err := Parse(bytes.NewReader(out.Bytes()))
	if err != nil {
		return nil, fmt.Errorf("%w: %w", ErrNotRenderable, err)
	}
	want, err := json.Marshal(written(b))
	if err != nil {
		return nil, err
	}
	got, err := json.Marshal(written(again))
	if err != nil {
		return nil, err
	}
	if !bytes.Equal(want, got) {
		return nil, ErrNotRenderable
	}
	return out.Bytes(), nil
}

// written returns a copy of b with only what a manifest can say.
func written(b *Bundle) *Bundle {
	c := *b
	strip := func(s WorkloadSpec) WorkloadSpec {
		s.ConfigFiles, s.ConfigEnv, s.SecretVersions = nil, nil, nil
		return s
	}
	c.Workloads, c.CronJobs = nil, nil
	for _, w := range b.Workloads {
		w.Spec = strip(w.Spec)
		c.Workloads = append(c.Workloads, w)
	}
	for _, j := range b.CronJobs {
		j.Spec.Job = strip(j.Spec.Job)
		c.CronJobs = append(c.CronJobs, j)
	}
	return &c
}

// dropEmptyScaling removes "scaling: {mode: ""}", which a workload that sets
// no scaling is encoded with.
func dropEmptyScaling(n *yaml.Node) {
	if n.Kind != yaml.MappingNode {
		return
	}
	for i := 0; i+1 < len(n.Content); i += 2 {
		k, v := n.Content[i].Value, n.Content[i+1]
		if k == "job" {
			dropEmptyScaling(v)
		}
		if k == "scaling" && v.Kind == yaml.MappingNode && len(v.Content) == 2 && v.Content[0].Value == "mode" && v.Content[1].Value == "" {
			n.Content = append(n.Content[:i:i], n.Content[i+2:]...)
			return
		}
	}
}

func blockStyle(n *yaml.Node) {
	if n.Kind == yaml.MappingNode || n.Kind == yaml.SequenceNode {
		n.Style = 0
	}
	for _, c := range n.Content {
		blockStyle(c)
	}
}
