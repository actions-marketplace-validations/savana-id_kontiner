// Package traefik builds the ingress controller that kt setup traefik
// installs: one Traefik for every Ingress of every Box, in the system Box
// master.IngressBox (on the master's own worker when it has one).
//
// Traefik reads its routes from the master (GET /api/v1/ingress/traefik,
// Traefik's HTTP provider, over mTLS with an ingress identity), so an
// applied Ingress needs no restart and no file on the host. The agent that
// runs Traefik opens the HostPorts (80 and 443 by default) and forwards
// them with a PROXY protocol header, then reads back from Traefik's API
// which configuration generation it loaded and acknowledges it, which is
// what an Ingress's rollout waits for.
package traefik

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/url"
	"sort"
	"strconv"
	"strings"

	"go.yaml.in/yaml/v3"

	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/master"
	"github.com/savana-id/kontiner/internal/podnet"
)

// Image is pinned to a minor release: an upgrade of Kontiner moves it, and
// kt setup traefik then rolls the Box forward.
const Image = "docker.io/library/traefik:v3.6"

// Box and workload names (the master knows them too).
const (
	Box      = master.IngressBox
	Workload = master.IngressWorkload
)

// Ports inside the instance (unprivileged: workloads have no capabilities).
const (
	WebPort       = 8000
	WebSecurePort = 8443
	// APIPort serves /ping and the read-only API the agent checks the
	// loaded generation with. Only this Box and the agent reach it.
	APIPort = 8080
)

// Default host ports.
const (
	DefaultHTTPPort  = 80
	DefaultHTTPSPort = 443
)

// Service names of the host ports.
const (
	WebService       = "web"
	WebSecureService = "websecure"
)

// Files kt setup traefik writes and reads back.
const (
	StaticConfig = "/etc/traefik/traefik.yml"
	CAFile       = "/etc/traefik/kontiner/ca.crt"
	CertFile     = "/etc/traefik/kontiner/client.crt"
	KeyFile      = "/etc/traefik/kontiner/client.key"
)

// GenerationMiddleware is a middleware no router uses: its header value is
// the master's configuration generation, so the agent can tell from
// Traefik's API which generation is live.
const (
	GenerationMiddleware = "kontiner-generation"
	GenerationHeader     = "X-Kontiner-Generation"
)

// ConfigPath is the master route Traefik polls.
const ConfigPath = "/api/v1/ingress/traefik"

// Options configure the Box.
type Options struct {
	// MasterURL is the API as instances reach it (https://host:port).
	MasterURL string
	CA        string
	Cert      string
	Key       string
	HTTPPort  int
	HTTPSPort int
}

type doc struct {
	APIVersion string `yaml:"apiVersion"`
	Kind       string `yaml:"kind"`
	Metadata   struct {
		Name string `yaml:"name"`
	} `yaml:"metadata"`
	Spec any `yaml:"spec"`
}

func newDoc(kind, name string, spec any) doc {
	d := doc{APIVersion: manifest.APIVersion, Kind: kind, Spec: spec}
	d.Metadata.Name = name
	return d
}

// Manifest returns the Box manifest (YAML) for o.
func Manifest(o Options) ([]byte, error) {
	u, err := url.Parse(o.MasterURL)
	if err != nil || u.Scheme != "https" || u.Hostname() == "" || (u.Path != "" && u.Path != "/") {
		return nil, fmt.Errorf("traefik: master URL %q must be https://HOST:PORT", o.MasterURL)
	}
	if o.CA == "" || o.Cert == "" || o.Key == "" {
		return nil, fmt.Errorf("traefik: reading routes from the master needs the ingress identity")
	}
	if o.HTTPPort == 0 {
		o.HTTPPort = DefaultHTTPPort
	}
	if o.HTTPSPort == 0 {
		o.HTTPSPort = DefaultHTTPSPort
	}
	for _, p := range []int{o.HTTPPort, o.HTTPSPort} {
		if p < 1 || p > 65535 || (p >= podnet.NodePortMin && p <= podnet.NodePortMax) {
			return nil, fmt.Errorf("traefik: host port %d must be 1-65535 and outside the NodePort range %d-%d", p, podnet.NodePortMin, podnet.NodePortMax)
		}
	}
	if o.HTTPPort == o.HTTPSPort {
		return nil, fmt.Errorf("traefik: the HTTP and HTTPS ports must differ")
	}
	members := []manifest.Member{
		{Kind: "Workload", Name: Workload},
		{Kind: "Service", Name: WebService}, {Kind: "Service", Name: WebSecureService},
	}
	docs := []doc{
		newDoc("Box", Box, map[string]any{"members": members}),
		newDoc("Workload", Workload, manifest.WorkloadSpec{
			Image: Image, Replicas: 1,
			Args: []string{"--configFile=" + StaticConfig},
			Resources: manifest.Resources{Requests: manifest.ResourceList{CPU: "100m", Memory: "64Mi"},
				Limits: manifest.ResourceList{CPU: "1000m", Memory: "512Mi", PIDs: 512}},
			Files: []manifest.File{
				{Path: StaticConfig, Content: staticConfig(strings.TrimSuffix(o.MasterURL, "/"))},
				{Path: CAFile, Content: o.CA}, {Path: CertFile, Content: o.Cert}, {Path: KeyFile, Content: o.Key},
			},
			Readiness: &manifest.Probe{Path: "/ping", Port: APIPort},
			// One Traefik owns the host ports: stop the old one first, and
			// never scale it out.
			Rollout:          manifest.Rollout{MaxSurge: ptr(0), MaxUnavailable: ptr(1)},
			Scaling:          manifest.Scaling{Mode: "manual"},
			ProgressDeadline: "10m",
		}),
		newDoc("Service", WebService, manifest.ServiceSpec{Workload: Workload, Protocol: "tcp", Port: WebPort, TargetPort: WebPort,
			Type: manifest.ServiceTypeHostPort, HostPort: o.HTTPPort}),
		newDoc("Service", WebSecureService, manifest.ServiceSpec{Workload: Workload, Protocol: "tcp", Port: WebSecurePort, TargetPort: WebSecurePort,
			Type: manifest.ServiceTypeHostPort, HostPort: o.HTTPSPort}),
	}
	var out bytes.Buffer
	out.WriteString("# Generated by kt setup traefik; re-run it rather than editing.\n")
	for i, d := range docs {
		if i > 0 {
			out.WriteString("---\n")
		}
		enc := yaml.NewEncoder(&out)
		enc.SetIndent(2)
		if err := enc.Encode(d); err != nil {
			return nil, err
		}
		enc.Close()
	}
	if _, err := manifest.Parse(bytes.NewReader(out.Bytes())); err != nil {
		return nil, fmt.Errorf("traefik: generated manifest is invalid: %w", err)
	}
	return out.Bytes(), nil
}

func ptr(n int) *int { return &n }

// staticConfig: entry points behind the agent's proxy (PROXY protocol from
// the instance network only), the API for the agent, and the master as
// the only provider.
func staticConfig(masterURL string) string {
	return fmt.Sprintf(`# Traefik static configuration, generated by kt setup traefik.
global:
  checkNewVersion: false
  sendAnonymousUsage: false
log:
  level: WARN
# JSON access log on stdout: the worker ships it to Loki, where the
# Kontiner dashboards compute traffic and latency per Ingress.
accessLog:
  format: json
  fields:
    headers:
      defaultMode: drop
entryPoints:
  web:
    address: ":%[1]d"
    proxyProtocol:
      trustedIPs: [%[4]q]
  websecure:
    address: ":%[2]d"
    proxyProtocol:
      trustedIPs: [%[4]q]
  traefik:
    address: ":%[3]d"
ping:
  entryPoint: traefik
api:
  insecure: true
  dashboard: false
providers:
  http:
    endpoint: %[5]q
    pollInterval: 5s
    pollTimeout: 5s
    tls:
      ca: %[6]s
      cert: %[7]s
      key: %[8]s
`, WebPort, WebSecurePort, APIPort, podnet.DefaultClusterCIDR, masterURL+ConfigPath, CAFile, CertFile, KeyFile)
}

// FileContent returns the content of the file at path in the Traefik
// workload of a parsed Box ("" if absent).
func FileContent(b manifest.Bundle, path string) string {
	for _, w := range b.Workloads {
		if w.Name != Workload {
			continue
		}
		for _, f := range w.Spec.Files {
			if f.Path == path {
				return f.Content
			}
		}
	}
	return ""
}

// HostPorts returns the HTTP and HTTPS host ports of a parsed Box (0 if
// absent).
func HostPorts(b manifest.Bundle) (httpPort, httpsPort int) {
	for _, s := range b.Services {
		switch s.Name {
		case WebService:
			httpPort = s.Spec.HostPort
		case WebSecureService:
			httpsPort = s.Spec.HostPort
		}
	}
	return
}

// Dynamic renders the master's route table as Traefik dynamic
// configuration (JSON, for the HTTP provider). Every Ingress becomes a
// router on the web entry point; one with a certificate also gets a router
// on websecure, and its web router redirects there.
func Dynamic(c master.IngressConfig, certs []master.TLSPair) ([]byte, error) {
	type server struct {
		URL string `json:"url"`
	}
	type service struct {
		LoadBalancer struct {
			Servers []server `json:"servers"`
		} `json:"loadBalancer"`
	}
	type router struct {
		EntryPoints []string  `json:"entryPoints"`
		Rule        string    `json:"rule"`
		Service     string    `json:"service"`
		Middlewares []string  `json:"middlewares,omitempty"`
		TLS         *struct{} `json:"tls,omitempty"`
	}
	type cert struct {
		CertFile string `json:"certFile"`
		KeyFile  string `json:"keyFile"`
	}
	withTLS := map[string]bool{}
	for _, p := range certs {
		withTLS[p.Host] = true
	}
	routers := map[string]router{}
	services := map[string]service{}
	for _, r := range c.Routes {
		name := ServiceName(r.Box, r.Ingress)
		var svc service
		svc.LoadBalancer.Servers = []server{}
		for _, b := range r.Backends {
			svc.LoadBalancer.Servers = append(svc.LoadBalancer.Servers, server{URL: "http://" + b.Address})
		}
		services[name] = svc
		rule := "Host(`" + r.Host + "`)"
		if r.Path != "" && r.Path != "/" {
			rule += " && PathPrefix(`" + r.Path + "`)"
		}
		web := router{EntryPoints: []string{"web"}, Rule: rule, Service: name}
		if withTLS[r.Host] {
			web.Middlewares = []string{"kontiner-https"}
			routers[name+"-tls"] = router{EntryPoints: []string{"websecure"}, Rule: rule, Service: name, TLS: &struct{}{}}
		}
		routers[name] = web
	}
	pairs := append([]master.TLSPair(nil), certs...)
	sort.Slice(pairs, func(i, j int) bool { return pairs[i].Host < pairs[j].Host })
	cs := []cert{}
	for _, p := range pairs {
		cs = append(cs, cert{CertFile: string(p.Cert), KeyFile: string(p.Key)})
	}
	out := map[string]any{
		"http": map[string]any{
			"routers":  routers,
			"services": services,
			"middlewares": map[string]any{
				GenerationMiddleware: map[string]any{"headers": map[string]any{
					"customRequestHeaders": map[string]string{GenerationHeader: strconv.FormatUint(c.Generation, 10)}}},
				"kontiner-https": map[string]any{"redirectScheme": map[string]any{"scheme": "https", "permanent": true}},
			},
		},
	}
	if len(cs) > 0 {
		out["tls"] = map[string]any{"certificates": cs}
	}
	return json.Marshal(out)
}

// ServiceName names an Ingress's router and service in Traefik, and so in
// its access log (ServiceName "BOX_INGRESS@http"). Box and Ingress names are
// DNS labels, so the "_" splits them unambiguously.
func ServiceName(box, ingress string) string { return box + "_" + ingress }

// LoadedGeneration extracts the generation from Traefik's API answer for
// GET /api/http/middlewares/kontiner-generation@http.
func LoadedGeneration(body []byte) (uint64, error) {
	var mw struct {
		Headers struct {
			CustomRequestHeaders map[string]string `json:"customRequestHeaders"`
		} `json:"headers"`
	}
	if err := json.Unmarshal(body, &mw); err != nil {
		return 0, fmt.Errorf("traefik api: %w", err)
	}
	v, ok := mw.Headers.CustomRequestHeaders[GenerationHeader]
	if !ok {
		return 0, fmt.Errorf("traefik api: no %s in middleware %s", GenerationHeader, GenerationMiddleware)
	}
	return strconv.ParseUint(v, 10, 64)
}

// GenerationURL is where the agent reads the loaded generation from a
// Traefik instance at ip.
func GenerationURL(ip string) string {
	return "http://" + ip + ":" + strconv.Itoa(APIPort) + "/api/http/middlewares/" + GenerationMiddleware + "@http"
}
