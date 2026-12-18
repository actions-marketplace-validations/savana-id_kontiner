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
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"regexp"
	"sort"
	"strings"
	"time"

	"go.yaml.in/yaml/v3"

	"github.com/savana-id/kontiner/internal/cron"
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
	Members   []Member   `yaml:"members" json:"members"`
	APIAccess *APIAccess `yaml:"apiAccess,omitempty" json:"apiAccess,omitempty"`
}

// APIAccess grants an in-cluster Box identity access to a single target Box.
// API access scopes.
const (
	// ScopeSecretsWrite lets the Box's plugin write Secrets of one target Box.
	ScopeSecretsWrite = "secrets:write"
	// ScopeObjects lets the Box's plugin read and watch the objects of the
	// kinds it owns, in every Box, and report their status.
	ScopeObjects = "objects"
)

// MaxObjectSpec bounds one plugin object's spec (JSON).
const MaxObjectSpec = 64 << 10

type APIAccess struct {
	Scope string   `yaml:"scope" json:"scope"`
	Boxes []string `yaml:"boxes" json:"boxes"`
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

// EnvVar is one environment variable.
type EnvVar struct {
	Name  string `yaml:"name" json:"name"`
	Value string `yaml:"value" json:"value"`
}

// Limits on a workload's environment.
const (
	MaxEnv      = 128
	MaxEnvBytes = 64 << 10 // names and values together
)

var envNameRE = regexp.MustCompile(`^[A-Za-z_][A-Za-z0-9_]*$`)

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

// SecretMount renders a Box-local Secret to tmpfs.
type ExternalSecretSpec struct {
	VaultPath string `yaml:"vaultPath,omitempty" json:"vaultPath,omitempty"`
}

// ExternalConfigSpec declares a Box Config that a plugin keeps in sync
// from Vault (kontiner/BOX/VAULTPATH, or the Config's name).
type ExternalConfigSpec struct {
	VaultPath string `yaml:"vaultPath,omitempty" json:"vaultPath,omitempty"`
}

type SecretEnvRef struct {
	Ref string `yaml:"ref" json:"ref"`
}

// ImagePullSecret names a Box Secret holding registry credentials for
// pulling the workload's image: key config.json (a Docker config with
// "auths"), or keys registry, username, and password.
type ImagePullSecret struct {
	Ref string `yaml:"ref" json:"ref"`
}

// MaxImagePullSecrets caps imagePullSecrets per workload.
const MaxImagePullSecrets = 8

type SecretMount struct {
	Ref       string `yaml:"ref" json:"ref"`
	MountPath string `yaml:"mountPath" json:"mountPath"`
}

// ConfigMount mounts every key of a Box Config as a read-only file
// MountPath/KEY. Configs are created and edited with kt config, not in the
// manifest.
type ConfigMount struct {
	Ref       string `yaml:"ref" json:"ref"`
	MountPath string `yaml:"mountPath" json:"mountPath"`
}

// ConfigEnvRef sets one environment variable per key of a Box Config.
type ConfigEnvRef struct {
	Ref string `yaml:"ref" json:"ref"`
}

// MaxConfigRefs bounds the Config references of one workload.
const MaxConfigRefs = 16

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

// Defaults of horizontal scaling.
const (
	DefaultMinReplicas          = 1
	DefaultMaxReplicas          = 2
	DefaultTargetCPUUtilization = 0.7
)

// Scaling selects one scaling mode. With no mode, a workload scales
// horizontally by default (see WorkloadSpec.Autoscale).
type Scaling struct {
	Mode                 string  `yaml:"mode" json:"mode"` // manual, horizontal, verticalRecommend
	MinReplicas          int     `yaml:"minReplicas,omitempty" json:"minReplicas,omitempty"`
	MaxReplicas          int     `yaml:"maxReplicas,omitempty" json:"maxReplicas,omitempty"`
	TargetCPUUtilization float64 `yaml:"targetCPUUtilization,omitempty" json:"targetCPUUtilization,omitempty"`
}

// Autoscale returns the workload's horizontal scaling with its defaults
// filled in, and whether the workload scales horizontally.
//
// Mode horizontal scales; manual and verticalRecommend do not. With no mode,
// a workload that sets minReplicas, maxReplicas, or targetCPUUtilization
// scales, and so, by default, does one that can: stateless (no volumes),
// with a CPU request, and at least one replica. Set mode manual to keep a
// fixed count.
//
// Defaults: minReplicas 1, targetCPUUtilization 0.7, and maxReplicas 2, or
// replicas or minReplicas when that is higher.
func (s WorkloadSpec) Autoscale() (Scaling, bool) {
	sc := s.Scaling
	switch sc.Mode {
	case "manual", "verticalRecommend":
		return sc, false
	case "":
		if sc == (Scaling{}) && (len(s.Volumes) > 0 || s.Resources.Requests.CPU == "" || s.Replicas < 1) {
			return sc, false
		}
	}
	sc.Mode = "horizontal"
	if sc.MinReplicas == 0 {
		sc.MinReplicas = DefaultMinReplicas
	}
	if sc.MaxReplicas == 0 {
		sc.MaxReplicas = max(DefaultMaxReplicas, sc.MinReplicas, s.Replicas)
	}
	if sc.TargetCPUUtilization == 0 {
		sc.TargetCPUUtilization = DefaultTargetCPUUtilization
	}
	return sc, true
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
	// Command replaces the image's ENTRYPOINT, and Args its CMD. Setting
	// Command alone drops the image's CMD too.
	Command []string `yaml:"command,omitempty" json:"command,omitempty"`
	Args    []string `yaml:"args,omitempty" json:"args,omitempty"`
	// User runs the process as this user instead of the image's USER:
	// name, uid, name:group, or uid:gid, resolved in the image. Images
	// that start as root and switch users themselves (gosu, su-exec,
	// setpriv) need it, since workloads run without capabilities.
	User          string         `yaml:"user,omitempty" json:"user,omitempty"`
	Resources     Resources      `yaml:"resources" json:"resources"`
	Volumes       []VolumeMount  `yaml:"volumes,omitempty" json:"volumes,omitempty"`
	Secrets       []SecretMount  `yaml:"secrets,omitempty" json:"secrets,omitempty"`
	SecretEnvFrom []SecretEnvRef `yaml:"secretEnvFrom,omitempty" json:"secretEnvFrom,omitempty"`
	// ImagePullSecrets name Box Secrets with credentials for the image's
	// registry. The worker asks the master for them before each pull and
	// tries them before its own registry-auth.json. Changing such a Secret
	// does not roll the workload out: the next pull uses the new value.
	ImagePullSecrets []ImagePullSecret `yaml:"imagePullSecrets,omitempty" json:"imagePullSecrets,omitempty"`
	// Env sets environment variables, over the image's (same name: this
	// wins). Not for secrets: they are stored with the Box revision.
	Env []EnvVar `yaml:"env,omitempty" json:"env,omitempty"`
	// Files are small configuration files mounted read-only into every
	// instance (no secrets: they are stored with the Box revision).
	Files []File `yaml:"files,omitempty" json:"files,omitempty"`
	// Configs and ConfigEnvFrom use Box Configs (kt config).
	Configs       []ConfigMount  `yaml:"configs,omitempty" json:"configs,omitempty"`
	ConfigEnvFrom []ConfigEnvRef `yaml:"configEnvFrom,omitempty" json:"configEnvFrom,omitempty"`
	// ConfigFiles and ConfigEnv hold the contents of the Configs as the
	// master resolved them when it recorded the revision (never written in a
	// manifest). They are part of the spec, so editing a Config changes the
	// spec and rolls the workload out again.
	ConfigFiles []File   `yaml:"-" json:"configFiles,omitempty"`
	ConfigEnv   []EnvVar `yaml:"-" json:"configEnv,omitempty"`
	// SecretVersions fingerprints the Secrets the workload uses (name ->
	// a hash of the stored ciphertext, never the values), as the master saw
	// them when it recorded the revision: a changed Secret changes the spec
	// and rolls the workload out. Never written in a manifest.
	SecretVersions map[string]string `yaml:"-" json:"secretVersions,omitempty"`
	Readiness      *Probe            `yaml:"readiness,omitempty" json:"readiness,omitempty"`
	Init           *Init             `yaml:"init,omitempty" json:"init,omitempty"`
	Scaling        Scaling           `yaml:"scaling" json:"scaling"`
	Rollout        Rollout           `yaml:"rollout,omitempty" json:"rollout,omitempty"`
	// ProgressDeadline fails a rollout that has not converged in this long
	// (default 10m).
	ProgressDeadline string `yaml:"progressDeadline,omitempty" json:"progressDeadline,omitempty"`
	// RestartedAt (RFC 3339) is set by kt rollout restart. Changing it
	// replaces every instance with a rolling update although nothing else
	// changed. An apply that leaves it out keeps the current value.
	RestartedAt string `yaml:"restartedAt,omitempty" json:"restartedAt,omitempty"`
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
	// HostPort (type HostPort) opens the Service at this port on the
	// address of each worker that runs the workload. Only the ingress Box
	// that kt setup traefik installs may use it.
	HostPort int `yaml:"hostPort,omitempty" json:"hostPort,omitempty"`
	// ShareWith lets instances of other Boxes reach the Service at
	// SERVICE.BOX:targetPort, on any worker: the Box names, or ["*"] for
	// every Box. Empty keeps the Service inside its own Box.
	ShareWith []string `yaml:"shareWith,omitempty" json:"shareWith,omitempty"`
}

// ServiceTypeNodePort opens a Service on every worker.
const ServiceTypeNodePort = "NodePort"

// ServiceTypeHostPort opens a Service on the workers running it, at any
// port (the ingress Box only).
const ServiceTypeHostPort = "HostPort"

// IngressSpec routes a public host/path to a Service.
type IngressSpec struct {
	Host    string `yaml:"host" json:"host"`
	Path    string `yaml:"path" json:"path"`
	Service string `yaml:"service" json:"service"`
	TLSRef  string `yaml:"tlsRef" json:"tlsRef"`
}

// CronJobSpec runs a one-shot job on a schedule.
type CronJobSpec struct {
	// Schedule is a five-field cron expression (minute hour day-of-month
	// month day-of-week) or a shorthand such as @daily.
	Schedule string `yaml:"schedule" json:"schedule"`
	// TimeZone is an IANA name (e.g. Asia/Jakarta); UTC when empty.
	TimeZone string `yaml:"timeZone,omitempty" json:"timeZone,omitempty"`
	// ConcurrencyPolicy when a run is due while the previous one still
	// runs: Forbid (default: skip the new one), Allow, or Replace (stop the
	// running one).
	ConcurrencyPolicy string `yaml:"concurrencyPolicy,omitempty" json:"concurrencyPolicy,omitempty"`
	// StartingDeadline: a run that could not start within this of its
	// scheduled time (master down) is skipped. Default 5m.
	StartingDeadline string `yaml:"startingDeadline,omitempty" json:"startingDeadline,omitempty"`
	// ActiveDeadline stops a run that takes longer. Default 1h.
	ActiveDeadline string `yaml:"activeDeadline,omitempty" json:"activeDeadline,omitempty"`
	// Suspend stops new runs; a running one finishes.
	Suspend bool `yaml:"suspend,omitempty" json:"suspend,omitempty"`
	// History keeps this many finished runs of each outcome (succeeded,
	// failed) with their logs. Default 3.
	History *int `yaml:"history,omitempty" json:"history,omitempty"`
	// Job is what each run executes: a Workload spec without replicas,
	// volumes, readiness, init, scaling, or rollout. A run succeeds when its
	// process exits 0.
	Job WorkloadSpec `yaml:"job" json:"job"`
}

// Concurrency policies of a CronJob.
const (
	ConcurrencyForbid  = "Forbid"
	ConcurrencyAllow   = "Allow"
	ConcurrencyReplace = "Replace"
)

// CronJob defaults and limits.
const (
	DefaultStartingDeadline = 5 * time.Minute
	DefaultActiveDeadline   = time.Hour
	DefaultCronHistory      = 3
	MaxCronHistory          = 20
)

// Policy returns the concurrency policy, defaulted.
func (c CronJobSpec) Policy() string {
	if c.ConcurrencyPolicy == "" {
		return ConcurrencyForbid
	}
	return c.ConcurrencyPolicy
}

// StartWithin returns the starting deadline, defaulted.
func (c CronJobSpec) StartWithin() time.Duration {
	if d, err := time.ParseDuration(c.StartingDeadline); err == nil && d > 0 {
		return d
	}
	return DefaultStartingDeadline
}

// RunFor returns the active deadline, defaulted.
func (c CronJobSpec) RunFor() time.Duration {
	if d, err := time.ParseDuration(c.ActiveDeadline); err == nil && d > 0 {
		return d
	}
	return DefaultActiveDeadline
}

// Keep returns how many finished runs of each outcome to keep.
func (c CronJobSpec) Keep() int {
	if c.History == nil {
		return DefaultCronHistory
	}
	return *c.History
}

// Location returns the schedule's time zone (validated by Parse).
func (c CronJobSpec) Location() *time.Location {
	if c.TimeZone == "" {
		return time.UTC
	}
	if l, err := time.LoadLocation(c.TimeZone); err == nil {
		return l
	}
	return time.UTC
}

// Object is a document of a kind that a plugin registered (see
// docs/plugin-kinds.md): its apiVersion is the plugin's GROUP/VERSION, not
// kontiner.io. The manifest only checks its shape; the master checks the
// kind is registered and the spec matches the kind's schema.
type Object struct {
	APIVersion string          `json:"apiVersion"`
	Kind       string          `json:"kind"`
	Name       string          `json:"name"`
	Spec       json.RawMessage `json:"spec"`
}

// Group returns the API group of the object's apiVersion.
func (o Object) Group() string { g, _, _ := strings.Cut(o.APIVersion, "/"); return g }

// BuiltinKind reports whether kind is one of Kontiner's own kinds.
func BuiltinKind(kind string) bool {
	switch kind {
	case "Box", "Volume", "Workload", "Service", "Ingress", "CronJob", "ExternalSecret", "ExternalConfig":
		return true
	}
	return false
}

var (
	kindRE = regexp.MustCompile(`^[A-Z][A-Za-z0-9]{0,62}$`)
	// groupRE: a DNS name with at least one dot, e.g. backup.example.io.
	groupRE   = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?(\.[a-z0-9]([a-z0-9-]{0,61}[a-z0-9])?)+$`)
	versionRE = regexp.MustCompile(`^v[0-9]+((alpha|beta)[0-9]+)?$`)
)

// ValidKind reports whether kind can name a plugin kind.
func ValidKind(kind string) bool { return kindRE.MatchString(kind) && !BuiltinKind(kind) }

// ValidGroup reports whether group can be a plugin kind's API group: a DNS
// name with a dot, outside kontiner.io.
func ValidGroup(group string) bool {
	return len(group) <= 253 && groupRE.MatchString(group) && group != "kontiner.io" && !strings.HasSuffix(group, ".kontiner.io")
}

// ValidVersion reports whether version can be a plugin kind's version
// (v1, v1alpha1, v2beta3).
func ValidVersion(version string) bool { return versionRE.MatchString(version) }

// pluginAPIVersion reports whether apiVersion is GROUP/VERSION of a plugin.
func pluginAPIVersion(apiVersion string) bool {
	g, v, ok := strings.Cut(apiVersion, "/")
	return ok && ValidGroup(g) && ValidVersion(v)
}

// Named pairs a name with a spec.
type Named[T any] struct {
	Name string `json:"name"`
	Spec T      `json:"spec"`
}

// Bundle is a parsed, validated Box manifest.
type Bundle struct {
	Box             string                      `json:"box"`
	APIAccess       *APIAccess                  `json:"apiAccess,omitempty"`
	Members         []Member                    `json:"members"`
	Volumes         []string                    `json:"volumes,omitempty"`
	Workloads       []Named[WorkloadSpec]       `json:"workloads,omitempty"`
	Services        []Named[ServiceSpec]        `json:"services,omitempty"`
	Ingresses       []Named[IngressSpec]        `json:"ingresses,omitempty"`
	CronJobs        []Named[CronJobSpec]        `json:"cronJobs,omitempty"`
	ExternalSecrets []Named[ExternalSecretSpec] `json:"externalSecrets,omitempty"`
	ExternalConfigs []Named[ExternalConfigSpec] `json:"externalConfigs,omitempty"`
	// Objects are the documents of plugin kinds, in manifest order.
	Objects []Object `json:"objects,omitempty"`
	// Agents are the workloads the master added for plugins whose kinds
	// the Box uses (never written in a manifest).
	Agents []AgentRef `json:"agents,omitempty"`
}

// AgentRef marks a workload of the Bundle as a plugin's per-Box agent.
type AgentRef struct {
	Plugin   string `json:"plugin"`
	Workload string `json:"workload"`
}

// Agent returns the plugin whose agent the workload is, if it is one.
func (b *Bundle) Agent(workload string) (string, bool) {
	for _, a := range b.Agents {
		if a.Workload == workload {
			return a.Plugin, true
		}
	}
	return "", false
}

// WithoutAgents returns a copy of b without the plugin agents: the Box as
// its manifest declared it.
func (b *Bundle) WithoutAgents() *Bundle {
	c := *b
	c.Agents = nil
	if len(b.Agents) == 0 {
		return &c
	}
	c.Members, c.Workloads = nil, nil
	for _, m := range b.Members {
		if _, ok := b.Agent(m.Name); !ok || m.Kind != "Workload" {
			c.Members = append(c.Members, m)
		}
	}
	for _, w := range b.Workloads {
		if _, ok := b.Agent(w.Name); !ok {
			c.Workloads = append(c.Workloads, w)
		}
	}
	return &c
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
var legacySecretRefRE = regexp.MustCompile(`^[a-z0-9][a-z0-9_\-]*(/[A-Za-z0-9_\-.]+)+$`)

// ValidName reports whether name is a Kontiner resource name.
func ValidName(name string) bool { return nameRE.MatchString(name) }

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
		plugin := h.APIVersion != APIVersion && pluginAPIVersion(h.APIVersion)
		if h.APIVersion != APIVersion && !plugin {
			p.add(where, "apiVersion must be %s, or GROUP/VERSION of a plugin kind (e.g. backup.example.io/v1), got %q", APIVersion, h.APIVersion)
			continue
		}
		if plugin && !ValidKind(h.Kind) {
			if BuiltinKind(h.Kind) {
				p.add(where, "kind %s is built in: use apiVersion %s", h.Kind, APIVersion)
			} else {
				p.add(where, "kind %q must start with an uppercase letter (A-Z, a-z, 0-9; at most 63)", h.Kind)
			}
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
		if plugin {
			if h.Spec.Kind != yaml.MappingNode {
				p.add(where, "spec is required and must be a mapping")
				continue
			}
			var v any
			if err := h.Spec.Decode(&v); err != nil {
				p.add(where, "spec: %v", err)
				continue
			}
			spec, err := json.Marshal(jsonable(v))
			if err != nil {
				p.add(where, "spec: %v", err)
				continue
			}
			b.Objects = append(b.Objects, Object{APIVersion: h.APIVersion, Kind: h.Kind, Name: h.Metadata.Name, Spec: spec})
			continue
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
				b.APIAccess = s.APIAccess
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
		case "ExternalSecret":
			var s ExternalSecretSpec
			if decodeSpec(&s) {
				b.ExternalSecrets = append(b.ExternalSecrets, Named[ExternalSecretSpec]{h.Metadata.Name, s})
			}
		case "ExternalConfig":
			var s ExternalConfigSpec
			if decodeSpec(&s) {
				b.ExternalConfigs = append(b.ExternalConfigs, Named[ExternalConfigSpec]{h.Metadata.Name, s})
			}
		case "Ingress":
			var s IngressSpec
			if decodeSpec(&s) {
				b.Ingresses = append(b.Ingresses, Named[IngressSpec]{h.Metadata.Name, s})
			}
		case "CronJob":
			var s CronJobSpec
			if decodeSpec(&s) {
				b.CronJobs = append(b.CronJobs, Named[CronJobSpec]{h.Metadata.Name, s})
			}
		case "Volume":
			p.add(where, "a Volume has no document: list it as a Box member and apply creates it")
		default:
			p.add(where, "unknown kind %q (Box, Workload, Service, Ingress, CronJob, ExternalSecret, ExternalConfig)", h.Kind)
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

// Validate checks a decoded Bundle as Parse does, e.g. a recorded Box with
// one workload changed through the API.
func Validate(b *Bundle) error {
	b.Volumes = nil // rebuilt from the members
	var p problems
	validate(b, &p)
	if len(p.list) > 0 {
		return &Error{Problems: p.list}
	}
	return nil
}

func validate(b *Bundle, p *problems) {
	members := map[string]bool{}
	where := fmt.Sprintf("Box %q", b.Box)
	if a := b.APIAccess; a != nil {
		switch a.Scope {
		case ScopeSecretsWrite:
			if len(a.Boxes) != 1 || !ValidName(a.Boxes[0]) || a.Boxes[0] == b.Box {
				p.add(where, "apiAccess scope secrets:write requires exactly one other target Box")
			}
		case ScopeObjects:
			if len(a.Boxes) != 0 {
				p.add(where, "apiAccess scope objects takes no boxes: it covers the kinds this Box's plugin owns, in every Box")
			}
		default:
			p.add(where, "apiAccess scope must be secrets:write or objects")
		}
	}
	if len(b.Members) == 0 {
		p.add(where, "spec.members is empty")
	}
	for _, m := range b.Members {
		key := m.Kind + "/" + m.Name
		switch {
		case !nameRE.MatchString(m.Name):
			p.add(where, "member %s: invalid name", key)
		case m.Kind == "Box" || !BuiltinKind(m.Kind) && !ValidKind(m.Kind):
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
	for _, o := range b.Objects {
		docs[o.Kind+"/"+o.Name] = true
		if len(o.Spec) > MaxObjectSpec {
			p.add(where, "%s %q: spec larger than %d bytes", o.Kind, o.Name, MaxObjectSpec)
		}
	}
	groups := map[string]string{}
	for _, o := range b.Objects {
		if g, ok := groups[o.Kind]; ok && g != o.APIVersion {
			p.add(where, "kind %s is used with two apiVersions (%s, %s)", o.Kind, g, o.APIVersion)
		}
		groups[o.Kind] = o.APIVersion
	}
	for _, secret := range b.ExternalSecrets {
		docs["ExternalSecret/"+secret.Name] = true
		if !ValidVaultPath(secret.Spec.VaultPath) {
			p.add(where, "ExternalSecret %q: invalid relative vaultPath", secret.Name)
		}
	}
	for _, c := range b.ExternalConfigs {
		docs["ExternalConfig/"+c.Name] = true
		if !ValidVaultPath(c.Spec.VaultPath) {
			p.add(where, "ExternalConfig %q: invalid relative vaultPath", c.Name)
		}
	}
	for _, w := range b.Workloads {
		docs["Workload/"+w.Name] = true
	}
	for _, s := range b.Services {
		docs["Service/"+s.Name] = true
	}
	for _, in := range b.Ingresses {
		docs["Ingress/"+in.Name] = true
	}
	for _, c := range b.CronJobs {
		docs["CronJob/"+c.Name] = true
		if members["Workload/"+c.Name] {
			p.add(where, "CronJob %s and Workload %s share a name: their instances, logs, and DNS name would mix", c.Name, c.Name)
		}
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
	for _, c := range b.CronJobs {
		validateCronJob(c, members, p)
	}
	workloadPorts := map[string]map[int]bool{}
	for _, w := range b.Workloads {
		if w.Spec.Readiness != nil {
			workloadPorts[w.Name] = map[int]bool{w.Spec.Readiness.Port: true}
		}
	}
	nodePorts := map[int]string{}
	hostPorts := map[int]string{}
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
		for _, c := range s.Spec.ShareWith {
			switch {
			case c == podnet.AllBoxes && len(s.Spec.ShareWith) > 1:
				p.add(at, "shareWith: %q already means every Box; list Box names or \"*\" alone", podnet.AllBoxes)
			case c != podnet.AllBoxes && !nameRE.MatchString(c):
				p.add(at, "shareWith: %q is not a Box name", c)
			}
		}
		if len(s.Spec.ShareWith) > 0 && s.Spec.Type == ServiceTypeHostPort {
			p.add(at, "shareWith does not apply to type: HostPort")
		}
		if s.Spec.HostPort != 0 && s.Spec.Type != ServiceTypeHostPort {
			p.add(at, "hostPort needs type: HostPort")
		}
		switch s.Spec.Type {
		case "", "ClusterIP":
			if s.Spec.NodePort != 0 {
				p.add(at, "nodePort needs type: NodePort")
			}
		case ServiceTypeHostPort:
			if !port(s.Spec.HostPort) {
				p.add(at, "hostPort must be 1-65535")
			} else if hostPorts[s.Spec.HostPort] != "" {
				p.add(at, "hostPort %d is also used by Service %q", s.Spec.HostPort, hostPorts[s.Spec.HostPort])
			} else {
				hostPorts[s.Spec.HostPort] = s.Name
			}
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

func validateCronJob(c Named[CronJobSpec], members map[string]bool, p *problems) {
	at := fmt.Sprintf("CronJob %q", c.Name)
	s := c.Spec
	if _, err := cron.Parse(s.Schedule); err != nil {
		p.add(at, "schedule: %v", err)
	}
	if s.TimeZone != "" {
		if _, err := time.LoadLocation(s.TimeZone); err != nil || s.TimeZone == "Local" {
			p.add(at, "timeZone %q is not an IANA time zone (e.g. Asia/Jakarta)", s.TimeZone)
		}
	}
	switch s.ConcurrencyPolicy {
	case "", ConcurrencyForbid, ConcurrencyAllow, ConcurrencyReplace:
	default:
		p.add(at, "concurrencyPolicy must be Forbid, Allow, or Replace")
	}
	for name, v := range map[string]string{"startingDeadline": s.StartingDeadline, "activeDeadline": s.ActiveDeadline} {
		if d, err := time.ParseDuration(v); v != "" && (err != nil || d < time.Minute) {
			p.add(at, "%s must be a duration of at least 1m (e.g. 30m)", name)
		}
	}
	if s.History != nil && (*s.History < 0 || *s.History > MaxCronHistory) {
		p.add(at, "history must be between 0 and %d", MaxCronHistory)
	}
	j := s.Job
	if j.Replicas != 0 {
		p.add(at, "job.replicas is not allowed: each run is one instance")
	}
	if len(j.Volumes) > 0 {
		p.add(at, "job.volumes are not supported yet: a volume has a single writer, its Workload")
	}
	if j.Readiness != nil || j.Init != nil || j.Scaling != (Scaling{}) || j.Rollout != (Rollout{}) || j.ProgressDeadline != "" {
		p.add(at, "job takes no readiness, init, scaling, rollout, or progressDeadline")
	}
	j.Replicas = 1
	checkWorkload(at+" job", j, members, p)
}

var vaultSegment = regexp.MustCompile(`^[A-Za-z0-9_.-]{1,128}$`)

func ValidVaultPath(path string) bool {
	if path == "" {
		return true
	}
	if len(path) > 900 {
		return false
	}
	for _, part := range strings.Split(path, "/") {
		if part == "." || part == ".." || !vaultSegment.MatchString(part) {
			return false
		}
	}
	return true
}

func validateWorkload(w Named[WorkloadSpec], members map[string]bool, p *problems) {
	seenSecrets := map[string]bool{}
	if len(w.Spec.SecretEnvFrom)+len(w.Spec.Secrets) > 64 {
		p.add(w.Name, "at most 64 Secret references per workload")
	}
	// secretEnvFrom names a Box Secret: one written with kt secret set, or
	// one an ExternalSecret member keeps in sync from Vault.
	for _, ref := range w.Spec.SecretEnvFrom {
		if !ValidName(ref.Ref) || seenSecrets[ref.Ref] {
			p.add(w.Name, "secretEnvFrom %q must name a Box Secret once", ref.Ref)
		}
		seenSecrets[ref.Ref] = true
	}

	checkWorkload(fmt.Sprintf("Workload %q", w.Name), w.Spec, members, p)
}

func checkWorkload(at string, s WorkloadSpec, members map[string]bool, p *problems) {
	if !imageRE.MatchString(s.Image) {
		p.add(at, "image %q must be registry/repository[:tag][@sha256:digest]", s.Image)
	}
	if s.Replicas < 0 {
		p.add(at, "replicas must not be negative")
	}
	if s.RestartedAt != "" {
		if _, err := time.Parse(time.RFC3339Nano, s.RestartedAt); err != nil {
			p.add(at, "restartedAt %q must be an RFC 3339 time", s.RestartedAt)
		}
	}
	for _, list := range [][]string{s.Command, s.Args} {
		for _, a := range list {
			if strings.ContainsRune(a, 0) {
				p.add(at, "command and args must not contain a NUL byte")
			}
		}
	}
	if len(s.Command) > 0 && s.Command[0] == "" {
		p.add(at, "command[0] must not be empty")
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
	if len(s.ImagePullSecrets) > MaxImagePullSecrets {
		p.add(at, "at most %d imagePullSecrets", MaxImagePullSecrets)
	}
	seenPull := map[string]bool{}
	for _, ps := range s.ImagePullSecrets {
		if !ValidName(ps.Ref) || seenPull[ps.Ref] {
			p.add(at, "imagePullSecrets ref %q must be a unique Box-local Secret name", ps.Ref)
		}
		seenPull[ps.Ref] = true
	}
	for _, sec := range s.Secrets {
		if !ValidName(sec.Ref) && !legacySecretRefRE.MatchString(sec.Ref) {
			p.add(at, "secret ref %q must be a Box-local name", sec.Ref)
		}
		if !absPath(sec.MountPath) || mounts[sec.MountPath] {
			p.add(at, "secret %q: mountPath must be a unique absolute path", sec.Ref)
		}
		mounts[sec.MountPath] = true
	}
	if len(s.Configs)+len(s.ConfigEnvFrom) > MaxConfigRefs {
		p.add(at, "at most %d Config references", MaxConfigRefs)
	}
	seenConfigs := map[string]bool{}
	for _, c := range s.Configs {
		if !ValidName(c.Ref) {
			p.add(at, "config ref %q must be a Box-local name", c.Ref)
		}
		if !absPath(c.MountPath) || mounts[c.MountPath] {
			p.add(at, "config %q: mountPath must be a unique absolute path", c.Ref)
		}
		mounts[c.MountPath] = true
	}
	for _, c := range s.ConfigEnvFrom {
		if !ValidName(c.Ref) || seenConfigs[c.Ref] {
			p.add(at, "configEnvFrom %q must name a Config once", c.Ref)
		}
		seenConfigs[c.Ref] = true
	}
	if len(s.Env) > MaxEnv {
		p.add(at, "at most %d env entries", MaxEnv)
	}
	if len(s.Env)+len(s.ConfigEnv) > 2*MaxEnv {
		p.add(at, "env and Config env total %d entries; at most %d", len(s.Env)+len(s.ConfigEnv), 2*MaxEnv)
	}
	configEnvSize := 0
	for _, e := range s.ConfigEnv {
		configEnvSize += len(e.Name) + len(e.Value)
		if !envNameRE.MatchString(e.Name) || len(e.Name) > 256 {
			p.add(at, "Config key %q is not a valid environment variable name (letters, digits, and _, not starting with a digit)", e.Name)
		}
		if strings.ContainsRune(e.Value, 0) {
			p.add(at, "Config env %s: value must not contain a NUL byte", e.Name)
		}
	}
	if configEnvSize > MaxEnvBytes {
		p.add(at, "Config env totals %d bytes; at most %d", configEnvSize, MaxEnvBytes)
	}
	envNames, envSize := map[string]bool{}, 0
	for _, e := range s.Env {
		envSize += len(e.Name) + len(e.Value)
		if !envNameRE.MatchString(e.Name) || len(e.Name) > 256 {
			p.add(at, "env name %q must be letters, digits, and _, not starting with a digit", e.Name)
		} else if envNames[e.Name] {
			p.add(at, "env %s is set twice", e.Name)
		}
		envNames[e.Name] = true
		if strings.ContainsRune(e.Value, 0) {
			p.add(at, "env %s: value must not contain a NUL byte", e.Name)
		}
	}
	if envSize > MaxEnvBytes {
		p.add(at, "env totals %d bytes; at most %d", envSize, MaxEnvBytes)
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
	// Resolved Config files land inside their Config's mountPath.
	if len(s.Files)+len(s.ConfigFiles) > 2*MaxFiles {
		p.add(at, "files and Config files total %d; at most %d", len(s.Files)+len(s.ConfigFiles), 2*MaxFiles)
	}
	size = 0
	for _, f := range s.ConfigFiles {
		size += len(f.Content)
		if !absPath(f.Path) {
			p.add(at, "Config file %q: path must be a clean absolute path", f.Path)
		}
	}
	if size > MaxFileBytes {
		p.add(at, "Config files total %d bytes; at most %d", size, MaxFileBytes)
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
	case "manual", "verticalRecommend":
		if s.Scaling.MinReplicas != 0 || s.Scaling.MaxReplicas != 0 || s.Scaling.TargetCPUUtilization != 0 {
			p.add(at, "minReplicas, maxReplicas, and targetCPUUtilization apply only to scaling mode horizontal")
		}
	case "", "horizontal":
		// Without a mode or bounds, the default applies only where it can.
		if s.Scaling == (Scaling{}) {
			break
		}
		sc, _ := s.Autoscale()
		spec := hpa.Spec{MinReplicas: sc.MinReplicas, MaxReplicas: sc.MaxReplicas, TargetCPUUtilization: sc.TargetCPUUtilization}
		if err := spec.Validate(len(s.Volumes)); err != nil {
			p.add(at, "scaling: %v", err)
		}
		if s.Resources.Requests.CPU == "" {
			p.add(at, "scaling mode horizontal needs resources.requests.cpu (utilization is relative to it)")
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

// jsonable turns YAML-decoded values into ones encoding/json accepts (YAML
// mappings may have non-string keys).
func jsonable(v any) any {
	switch t := v.(type) {
	case map[string]any:
		for k, x := range t {
			t[k] = jsonable(x)
		}
		return t
	case map[any]any:
		out := make(map[string]any, len(t))
		for k, x := range t {
			out[fmt.Sprint(k)] = jsonable(x)
		}
		return out
	case []any:
		for i, x := range t {
			t[i] = jsonable(x)
		}
		return t
	}
	return v
}
