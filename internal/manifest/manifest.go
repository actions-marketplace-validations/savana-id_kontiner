// Package manifest parses and validates Box manifests (kontiner.io/v1alpha1):
// one Box document followed by its Workload, Service, and Ingress documents.
// Volume members refer to volumes created separately (`kt volume
// create`), so they have no document.
//
// Decoding is strict: unknown fields are errors, so a typo is reported rather
// than silently ignored. Validation covers everything that can be checked
// without the cluster; references to existing volumes and capacity are checked
// by the controller when the Box is reconciled.
package manifest

import (
	"bytes"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/savana-id/kontiner/internal/hpa"
	"github.com/savana-id/kontiner/internal/ingress"
	"github.com/savana-id/kontiner/internal/podnet"
	"github.com/savana-id/kontiner/internal/quantity"
)

// APIVersion is the only supported manifest version.
const APIVersion = "kontiner.io/v1alpha1"

// MaxBytes bounds a manifest file.
const MaxBytes = 1 << 20

// Meta is common document metadata.
type Meta struct {
	Name string `yaml:"name" json:"name"`
}

type header struct {
	APIVersion string    `yaml:"apiVersion"`
	Kind       string    `yaml:"kind"`
	Metadata   Meta      `yaml:"metadata"`
	Spec       yaml.Node `yaml:"spec"`
}

// Member names one object in a Box.
type Member struct {
	Kind string `yaml:"kind" json:"kind"`
	Name string `yaml:"name" json:"name"`
}

// BoxSpec lists the Box's members.
type BoxSpec struct {
	Members []Member `yaml:"members" json:"members"`
}

// ResourceList is a quantity set as written in the manifest.
type ResourceList struct {
	CPU    string `yaml:"cpu,omitempty" json:"cpu,omitempty"`
	Memory string `yaml:"memory,omitempty" json:"memory,omitempty"`
	PIDs   int64  `yaml:"pids,omitempty" json:"pids,omitempty"`
}

// Resources are requests and limits.
type Resources struct {
	Requests ResourceList `yaml:"requests" json:"requests"`
	Limits   ResourceList `yaml:"limits,omitempty" json:"limits,omitempty"`
}

// VolumeMount attaches a named volume.
type VolumeMount struct {
	Name      string `yaml:"name" json:"name"`
	MountPath string `yaml:"mountPath" json:"mountPath"`
}

// File is a configuration file mounted read-only at Path.
type File struct {
	Path    string `yaml:"path" json:"path"`
	Content string `yaml:"content" json:"content"`
}

// Limits on a workload's files, which travel in every assignment.
const (
	MaxFiles     = 64
	MaxFileBytes = 256 << 10 // all files of one workload together
)

// SecretMount renders a Vault secret to tmpfs.
type SecretMount struct {
	Ref       string `yaml:"ref" json:"ref"`
	MountPath string `yaml:"mountPath" json:"mountPath"`
}

// Probe is an HTTP readiness probe.
type Probe struct {
	Path string `yaml:"path" json:"path"`
	Port int    `yaml:"port" json:"port"`
}

// Init is the native bootstrap step.
type Init struct {
	Profile string   `yaml:"profile,omitempty" json:"profile,omitempty"`
	Command []string `yaml:"command,omitempty" json:"command,omitempty"`
	Timeout string   `yaml:"timeout,omitempty" json:"timeout,omitempty"`
}

// Scaling selects one scaling mode.
type Scaling struct {
	Mode                 string  `yaml:"mode" json:"mode"` // manual, horizontal, verticalRecommend
	MinReplicas          int     `yaml:"minReplicas,omitempty" json:"minReplicas,omitempty"`
	MaxReplicas          int     `yaml:"maxReplicas,omitempty" json:"maxReplicas,omitempty"`
	TargetCPUUtilization float64 `yaml:"targetCPUUtilization,omitempty" json:"targetCPUUtilization,omitempty"`
}

// Rollout bounds a stateless update. MaxSurge is how many instances may run
// above replicas (default 1); MaxUnavailable how many of replicas may be not
// ready (default 0: no planned downtime). When the cluster has no room to
// surge, the update proceeds only as far as MaxUnavailable allows. Workloads
// with volumes always stop the old instance before starting the new one.
type Rollout struct {
	MaxSurge       *int `yaml:"maxSurge,omitempty" json:"maxSurge,omitempty"`
	MaxUnavailable *int `yaml:"maxUnavailable,omitempty" json:"maxUnavailable,omitempty"`
}

// Surge returns MaxSurge or its default.
func (r Rollout) Surge() int {
	if r.MaxSurge == nil {
		return 1
	}
	return *r.MaxSurge
}

// Unavailable returns MaxUnavailable or its default.
func (r Rollout) Unavailable() int {
	if r.MaxUnavailable == nil {
		return 0
	}
	return *r.MaxUnavailable
}

// DefaultProgressDeadline applies when a Workload sets none.
const DefaultProgressDeadline = 10 * time.Minute

// WorkloadSpec is a Workload.
type WorkloadSpec struct {
	Image    string `yaml:"image" json:"image"`
	Replicas int    `yaml:"replicas" json:"replicas"`
	// User runs the process as this user instead of the image's USER:
	// name, uid, name:group, or uid:gid, resolved in the image. Images
	// that start as root and switch users themselves (gosu, su-exec,
	// setpriv) need it, since workloads run without capabilities.
	User      string        `yaml:"user,omitempty" json:"user,omitempty"`
	Resources Resources     `yaml:"resources" json:"resources"`
	Volumes   []VolumeMount `yaml:"volumes,omitempty" json:"volumes,omitempty"`
	Secrets   []SecretMount `yaml:"secrets,omitempty" json:"secrets,omitempty"`
	// Files are small configuration files mounted read-only into every
	// instance (no secrets: they are stored with the Box revision).
	Files     []File  `yaml:"files,omitempty" json:"files,omitempty"`
	Readiness *Probe  `yaml:"readiness,omitempty" json:"readiness,omitempty"`
	Init      *Init   `yaml:"init,omitempty" json:"init,omitempty"`
	Scaling   Scaling `yaml:"scaling" json:"scaling"`
	Rollout   Rollout `yaml:"rollout,omitempty" json:"rollout,omitempty"`
	// ProgressDeadline fails a rollout that has not converged in this long
	// (default 10m).
	ProgressDeadline string `yaml:"progressDeadline,omitempty" json:"progressDeadline,omitempty"`
}

// Deadline returns the progress deadline.
func (s WorkloadSpec) Deadline() time.Duration {
	if d, err := time.ParseDuration(s.ProgressDeadline); err == nil && d > 0 {
		return d
	}
	return DefaultProgressDeadline
}

// ServiceSpec is a private Service.
type ServiceSpec struct {
	Workload   string `yaml:"workload" json:"workload"`
	Protocol   string `yaml:"protocol" json:"protocol"`
	Port       int    `yaml:"port" json:"port"`
	TargetPort int    `yaml:"targetPort" json:"targetPort"`
	// Type NodePort also opens the Service on every worker's address, at
	// NodePort (30000-32767; chosen by the master when 0). The default
	// type reaches the Service only from instances in the cluster.
	Type     string `yaml:"type,omitempty" json:"type,omitempty"`
	NodePort int    `yaml:"nodePort,omitempty" json:"nodePort,omitempty"`
}

// ServiceTypeNodePort opens a Service on every worker.
const ServiceTypeNodePort = "NodePort"

// IngressSpec routes a public host/path to a Service.
type IngressSpec struct {
	Host    string `yaml:"host" json:"host"`
	Path    string `yaml:"path" json:"path"`
	Service string `yaml:"service" json:"service"`
	TLSRef  string `yaml:"tlsRef" json:"tlsRef"`
}

// Named pairs a name with a spec.
type Named[T any] struct {
	Name string `json:"name"`
	Spec T      `json:"spec"`
}

// Bundle is a parsed, validated Box manifest.
type Bundle struct {
	Box       string                `json:"box"`
	Members   []Member              `json:"members"`
	Volumes   []string              `json:"volumes,omitempty"`
	Workloads []Named[WorkloadSpec] `json:"workloads,omitempty"`
	Services  []Named[ServiceSpec]  `json:"services,omitempty"`
	Ingresses []Named[IngressSpec]  `json:"ingresses,omitempty"`
}

// Error collects every validation problem, each prefixed with its location.
type Error struct{ Problems []string }

func (e *Error) Error() string {
	return "invalid manifest:\n  - " + strings.Join(e.Problems, "\n  - ")
}

// ErrInvalid is matched by errors.Is for any *Error.
var ErrInvalid = errors.New("invalid manifest")

// Is lets errors.Is(err, ErrInvalid) match.
func (e *Error) Is(target error) bool { return target == ErrInvalid }

type problems struct{ list []string }

func (p *problems) add(where, format string, args ...any) {
	p.list = append(p.list, where+": "+fmt.Sprintf(format, args...))
}

var nameRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?$`)
var imageRE = regexp.MustCompile(`^[a-z0-9][a-z0-9.\-]*(:[0-9]+)?/[a-z0-9._/\-]+(:[A-Za-z0-9._\-]{1,128})?(@sha256:[a-f0-9]{64})?$`)
var vaultRefRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_\-]*(/[A-Za-z0-9_\-.]+)+$`)

// Parse reads and validates a Box manifest.
func Parse(r io.Reader) (*Bundle, error) {
	raw, err := io.ReadAll(io.LimitReader(r, MaxBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > MaxBytes {
		return nil, &Error{Problems: []string{fmt.Sprintf("manifest larger than %d bytes", MaxBytes)}}
	}
	var p problems
	dec := yaml.NewDecoder(bytes.NewReader(raw))
	dec.KnownFields(true)

	var box *Bundle
	seen := map[string]bool{}
	b := &Bundle{}
	for i := 1; ; i++ {
		var h header
		err := dec.Decode(&h)
		if errors.Is(err, io.EOF) {
			break
		}
		where := fmt.Sprintf("document %d", i)
		if err != nil {
			p.add(where, "%v", err)
			break
		}
		if h.Kind != "" && h.Metadata.Name != "" {
			where = fmt.Sprintf("%s %q", h.Kind, h.Metadata.Name)
		}
		if h.APIVersion != APIVersion {
			p.add(where, "apiVersion must be %s, got %q", APIVersion, h.APIVersion)
			continue
		}
		if !nameRE.MatchString(h.Metadata.Name) {
			p.add(where, "metadata.name %q must be a lowercase DNS label (a-z, 0-9, -; at most 63)", h.Metadata.Name)
			continue
		}
		key := h.Kind + "/" + h.Metadata.Name
		if seen[key] {
			p.add(where, "duplicate document")
			continue
		}
		seen[key] = true
		decodeSpec := func(v any) bool {
			if h.Spec.Kind == 0 {
				p.add(where, "spec is required")
				return false
			}
			// Re-encode the node and decode strictly so unknown spec fields fail.
			buf, _ := yaml.Marshal(&h.Spec)
			d := yaml.NewDecoder(bytes.NewReader(buf))
			d.KnownFields(true)
			if err := d.Decode(v); err != nil {
				p.add(where, "spec: %v", err)
				return false
			}
			return true
		}
		switch h.Kind {
		case "Box":
			if box != nil {
				p.add(where, "a manifest holds exactly one Box")
				continue
			}
			if i != 1 {
				p.add(where, "the Box must be the first document")
			}
			var s BoxSpec
			if decodeSpec(&s) {
				b.Box, b.Members = h.Metadata.Name, s.Members
				box = b
			}
		case "Workload":
			var s WorkloadSpec
			if decodeSpec(&s) {
				b.Workloads = append(b.Workloads, Named[WorkloadSpec]{h.Metadata.Name, s})
			}
		case "Service":
			var s ServiceSpec
			if decodeSpec(&s) {
				b.Services = append(b.Services, Named[ServiceSpec]{h.Metadata.Name, s})
			}
		case "Ingress":
			var s IngressSpec
			if decodeSpec(&s) {
				b.Ingresses = append(b.Ingresses, Named[IngressSpec]{h.Metadata.Name, s})
			}
		case "Volume":
			p.add(where, "a Volume has no document: list it as a Box member and apply creates it")
		default:
			p.add(where, "unknown kind %q (Box, Workload, Service, Ingress)", h.Kind)
		}
	}
	if box == nil && len(p.list) == 0 {
		p.add("manifest", "no Box document")
	}
	if len(p.list) == 0 {
		validate(b, &p)
	}
	if len(p.list) > 0 {
		return nil, &Error{Problems: p.list}
	}
	return b, nil
}

func validate(b *Bundle, p *problems) {
	members := map[string]bool{}
	where := fmt.Sprintf("Box %q", b.Box)
	if len(b.Members) == 0 {
		p.add(where, "spec.members is empty")
	}
	for _, m := range b.Members {
		key := m.Kind + "/" + m.Name
		switch {
		case !nameRE.MatchString(m.Name):
			p.add(where, "member %s: invalid name", key)
		case m.Kind != "Volume" && m.Kind != "Workload" && m.Kind != "Service" && m.Kind != "Ingress":
			p.add(where, "member %s: unknown kind", key)
		case members[key]:
			p.add(where, "member %s listed twice", key)
		}
		members[key] = true
		if m.Kind == "Volume" {
			b.Volumes = append(b.Volumes, m.Name)
		}
	}
	docs := map[string]bool{}
	for _, w := range b.Workloads {
		docs["Workload/"+w.Name] = true
	}
	for _, s := range b.Services {
		docs["Service/"+s.Name] = true
	}
	for _, in := range b.Ingresses {
		docs["Ingress/"+in.Name] = true
	}
	for key := range docs {
		if !members[key] {
			p.add(where, "%s has a document but is not a member", key)
		}
	}
	for key := range members {
		if !strings.HasPrefix(key, "Volume/") && !docs[key] {
			p.add(where, "member %s has no document", key)
		}
	}

	for _, w := range b.Workloads {
		validateWorkload(w, members, p)
	}
	workloadPorts := map[string]map[int]bool{}
	for _, w := range b.Workloads {
		if w.Spec.Readiness != nil {
			workloadPorts[w.Name] = map[int]bool{w.Spec.Readiness.Port: true}
		}
	}
	nodePorts := map[int]string{}
	for _, s := range b.Services {
		at := fmt.Sprintf("Service %q", s.Name)
		if !docs["Workload/"+s.Spec.Workload] {
			p.add(at, "workload %q is not in this Box", s.Spec.Workload)
		}
		if s.Spec.Protocol != "http" && s.Spec.Protocol != "tcp" {
			p.add(at, "protocol must be http or tcp")
		}
		if !port(s.Spec.Port) || !port(s.Spec.TargetPort) {
			p.add(at, "port and targetPort must be 1-65535")
		}
		if s.Spec.TargetPort > 0 && s.Spec.TargetPort < 1024 {
			p.add(at, "targetPort %d is privileged; applications listen on 1024 or above and Service maps the port", s.Spec.TargetPort)
		}
		switch s.Spec.Type {
		case "", "ClusterIP":
			if s.Spec.NodePort != 0 {
				p.add(at, "nodePort needs type: NodePort")
			}
		case ServiceTypeNodePort:
			if np := s.Spec.NodePort; np != 0 && (np < podnet.NodePortMin || np > podnet.NodePortMax) {
				p.add(at, "nodePort %d must be %d-%d (or left out to have one chosen)", np, podnet.NodePortMin, podnet.NodePortMax)
			} else if np != 0 && nodePorts[np] != "" {
				p.add(at, "nodePort %d is also used by Service %q", np, nodePorts[np])
			}
			if s.Spec.NodePort != 0 && nodePorts[s.Spec.NodePort] == "" {
				nodePorts[s.Spec.NodePort] = s.Name
			}
		default:
			p.add(at, "type must be NodePort or left out")
		}
	}
	var rules []ingress.Rule
	for _, in := range b.Ingresses {
		at := fmt.Sprintf("Ingress %q", in.Name)
		if !docs["Service/"+in.Spec.Service] {
			p.add(at, "service %q is not in this Box", in.Spec.Service)
		}
		rules = append(rules, ingress.Rule{Host: in.Spec.Host, Path: in.Spec.Path, Service: in.Spec.Service, TLSRef: in.Spec.TLSRef})
	}
	if len(rules) > 0 {
		if err := ingress.Validate(rules); err != nil {
			p.add("Ingress", "%v", err)
		}
	}
	sort.Strings(b.Volumes)
}

var userRE = regexp.MustCompile(`^[A-Za-z0-9_][A-Za-z0-9_.-]{0,31}(:[A-Za-z0-9_][A-Za-z0-9_.-]{0,31})?$`)

func port(n int) bool { return n >= 1 && n <= 65535 }

func validateWorkload(w Named[WorkloadSpec], members map[string]bool, p *problems) {
	at := fmt.Sprintf("Workload %q", w.Name)
	s := w.Spec
	if !imageRE.MatchString(s.Image) {
		p.add(at, "image %q must be registry/repository[:tag][@sha256:digest]", s.Image)
	}
	if s.Replicas < 0 {
		p.add(at, "replicas must not be negative")
	}
	if s.User != "" && !userRE.MatchString(s.User) {
		p.add(at, "user %q must be name, uid, name:group, or uid:gid", s.User)
	}
	reqCPU, err1 := quantity.ParseCPUMillis(s.Resources.Requests.CPU)
	reqMem, err2 := quantity.ParseMemoryBytes(s.Resources.Requests.Memory)
	if err1 != nil || reqCPU <= 0 {
		p.add(at, "resources.requests.cpu is required (e.g. 250m)")
	}
	if err2 != nil || reqMem <= 0 {
		p.add(at, "resources.requests.memory is required (e.g. 128Mi)")
	}
	if l := s.Resources.Limits.CPU; l != "" {
		if v, err := quantity.ParseCPUMillis(l); err != nil || v < reqCPU {
			p.add(at, "resources.limits.cpu must be a quantity not below the request")
		}
	}
	if l := s.Resources.Limits.Memory; l != "" {
		if v, err := quantity.ParseMemoryBytes(l); err != nil || v < reqMem {
			p.add(at, "resources.limits.memory must be a quantity not below the request")
		}
	}
	if s.Resources.Limits.PIDs < 0 {
		p.add(at, "resources.limits.pids must not be negative")
	}
	mounts := map[string]bool{}
	for _, v := range s.Volumes {
		if !members["Volume/"+v.Name] {
			p.add(at, "volume %q is not a member of this Box", v.Name)
		}
		if !absPath(v.MountPath) || mounts[v.MountPath] {
			p.add(at, "volume %q: mountPath must be a unique absolute path", v.Name)
		}
		mounts[v.MountPath] = true
	}
	if len(s.Volumes) > 0 && s.Replicas > 1 {
		p.add(at, "a workload with volumes is single-writer: replicas must be 0 or 1")
	}
	for _, sec := range s.Secrets {
		if !vaultRefRE.MatchString(sec.Ref) {
			p.add(at, "secret ref %q must be a Vault path such as kv/app", sec.Ref)
		}
		if !absPath(sec.MountPath) || mounts[sec.MountPath] {
			p.add(at, "secret %q: mountPath must be a unique absolute path", sec.Ref)
		}
		mounts[sec.MountPath] = true
	}
	if len(s.Files) > MaxFiles {
		p.add(at, "at most %d files", MaxFiles)
	}
	size := 0
	for _, f := range s.Files {
		size += len(f.Content)
		if !absPath(f.Path) || mounts[f.Path] {
			p.add(at, "file %q: path must be a unique, clean absolute path", f.Path)
		}
		for m := range mounts {
			if strings.HasPrefix(f.Path, strings.TrimSuffix(m, "/")+"/") {
				p.add(at, "file %q is inside the mount at %s", f.Path, m)
			}
		}
		mounts[f.Path] = true
	}
	if size > MaxFileBytes {
		p.add(at, "files total %d bytes; at most %d", size, MaxFileBytes)
	}
	if r := s.Readiness; r != nil {
		if !strings.HasPrefix(r.Path, "/") || !port(r.Port) {
			p.add(at, "readiness needs an absolute path and a port 1-65535")
		}
	}
	if in := s.Init; in != nil && in.Timeout != "" {
		if d, err := time.ParseDuration(in.Timeout); err != nil || d <= 0 {
			p.add(at, "init.timeout must be a positive duration such as 30s")
		}
	}
	if d := s.ProgressDeadline; d != "" {
		if v, err := time.ParseDuration(d); err != nil || v < 30*time.Second || v > 24*time.Hour {
			p.add(at, "progressDeadline must be a duration between 30s and 24h")
		}
	}
	surge, unavail := s.Rollout.Surge(), s.Rollout.Unavailable()
	switch {
	case surge < 0 || unavail < 0:
		p.add(at, "rollout.maxSurge and rollout.maxUnavailable must not be negative")
	case surge == 0 && unavail == 0 && len(s.Volumes) == 0 && s.Replicas > 0:
		p.add(at, "rollout.maxSurge and rollout.maxUnavailable cannot both be 0: the update could never progress")
	case unavail > s.Replicas && s.Replicas > 0:
		p.add(at, "rollout.maxUnavailable must not exceed replicas")
	}
	if len(s.Volumes) > 0 && (s.Rollout.MaxSurge != nil || s.Rollout.MaxUnavailable != nil) {
		p.add(at, "rollout settings do not apply to a workload with volumes (it always stops the old instance first)")
	}
	switch s.Scaling.Mode {
	case "", "manual", "verticalRecommend":
		if s.Scaling.MinReplicas != 0 || s.Scaling.MaxReplicas != 0 || s.Scaling.TargetCPUUtilization != 0 {
			p.add(at, "minReplicas, maxReplicas, and targetCPUUtilization apply only to scaling mode horizontal")
		}
	case "horizontal":
		spec := hpa.Spec{MinReplicas: s.Scaling.MinReplicas, MaxReplicas: s.Scaling.MaxReplicas,
			TargetCPUUtilization: s.Scaling.TargetCPUUtilization}
		if err := spec.Validate(len(s.Volumes)); err != nil {
			p.add(at, "scaling: %v", err)
		}
	default:
		p.add(at, "scaling.mode must be manual, horizontal, or verticalRecommend")
	}
}

func absPath(p string) bool {
	if !strings.HasPrefix(p, "/") || p == "/" {
		return false
	}
	for _, seg := range strings.Split(p[1:], "/") {
		if seg == "" || seg == "." || seg == ".." {
			return false
		}
	}
	return true
}
