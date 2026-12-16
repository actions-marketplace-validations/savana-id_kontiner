package traefik

import (
	"bytes"
	"encoding/json"
	"strings"
	"testing"

	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/master"
)

func opts() Options {
	return Options{MasterURL: "https://10.0.0.5:9433", CA: "CA", Cert: "CERT", Key: "KEY"}
}

func TestManifest(t *testing.T) {
	raw, err := Manifest(opts())
	if err != nil {
		t.Fatal(err)
	}
	b, err := manifest.Parse(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if b.Box != master.IngressBox || !master.SystemBox(b.Box) || len(b.Workloads) != 1 || b.Workloads[0].Name != master.IngressWorkload {
		t.Fatalf("box %s workloads %+v", b.Box, b.Workloads)
	}
	if h, hs := HostPorts(*b); h != 80 || hs != 443 {
		t.Errorf("default host ports %d %d", h, hs)
	}
	for _, s := range b.Services {
		if s.Spec.Type != manifest.ServiceTypeHostPort {
			t.Errorf("service %s type %q", s.Name, s.Spec.Type)
		}
	}
	static := FileContent(*b, StaticConfig)
	for _, want := range []string{`endpoint: "https://10.0.0.5:9433/api/v1/ingress/traefik"`, "cert: " + CertFile, `trustedIPs: ["10.88.0.0/16"]`, `address: ":8443"`} {
		if !strings.Contains(static, want) {
			t.Errorf("static config lacks %q:\n%s", want, static)
		}
	}
	if FileContent(*b, KeyFile) != "KEY" || FileContent(*b, CAFile) != "CA" {
		t.Error("identity files not mounted")
	}
	if w := b.Workloads[0].Spec; w.Rollout.Surge() != 0 || w.Rollout.Unavailable() != 1 {
		t.Errorf("one Traefik owns the host ports: rollout %+v", w.Rollout)
	}

	o := opts()
	o.HTTPPort, o.HTTPSPort = 8080, 8443
	raw, _ = Manifest(o)
	b, _ = manifest.Parse(bytes.NewReader(raw))
	if h, hs := HostPorts(*b); h != 8080 || hs != 8443 {
		t.Errorf("custom host ports %d %d", h, hs)
	}
	for name, mod := range map[string]func(*Options){
		"http master":   func(o *Options) { o.MasterURL = "http://10.0.0.5:9433" },
		"no identity":   func(o *Options) { o.Key = "" },
		"nodeport port": func(o *Options) { o.HTTPPort = 30080 },
		"same ports":    func(o *Options) { o.HTTPPort, o.HTTPSPort = 8443, 8443 },
	} {
		o := opts()
		mod(&o)
		if _, err := Manifest(o); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestDynamic(t *testing.T) {
	c := master.IngressConfig{Generation: 7, Routes: []master.IngressRoute{
		{Box: "shop", Ingress: "web", Host: "shop.lab.example", Path: "/", Service: "web", TLSRef: "shop-tls",
			Backends: []master.Backend{{Address: "10.88.1.2:8080"}, {Address: "10.88.2.3:8080"}}},
		{Box: "blog", Ingress: "api", Host: "blog.lab.example", Path: "/api", Service: "api", Backends: []master.Backend{}},
	}}
	raw, err := Dynamic(c, []master.TLSPair{{Host: "shop.lab.example", Cert: []byte("C"), Key: []byte("K")}})
	if err != nil {
		t.Fatal(err)
	}
	var d struct {
		HTTP struct {
			Routers map[string]struct {
				EntryPoints []string  `json:"entryPoints"`
				Rule        string    `json:"rule"`
				Service     string    `json:"service"`
				Middlewares []string  `json:"middlewares"`
				TLS         *struct{} `json:"tls"`
			} `json:"routers"`
			Services map[string]struct {
				LoadBalancer struct {
					Servers []struct{ URL string } `json:"servers"`
				} `json:"loadBalancer"`
			} `json:"services"`
			Middlewares map[string]json.RawMessage `json:"middlewares"`
		} `json:"http"`
		TLS struct {
			Certificates []struct{ CertFile, KeyFile string } `json:"certificates"`
		} `json:"tls"`
	}
	if err := json.Unmarshal(raw, &d); err != nil {
		t.Fatal(err)
	}
	r := d.HTTP.Routers
	if r["shop-web"].Rule != "Host(`shop.lab.example`)" || r["shop-web"].Middlewares[0] != "kontiner-https" ||
		r["shop-web-tls"].TLS == nil || r["shop-web-tls"].EntryPoints[0] != "websecure" {
		t.Errorf("TLS host routers %+v", r)
	}
	if r["blog-api"].Rule != "Host(`blog.lab.example`) && PathPrefix(`/api`)" || len(r["blog-api"].Middlewares) != 0 {
		t.Errorf("plain host router %+v", r["blog-api"])
	}
	if _, ok := r["blog-api-tls"]; ok {
		t.Error("a host without a certificate got an HTTPS router")
	}
	if s := d.HTTP.Services["shop-web"].LoadBalancer.Servers; len(s) != 2 || s[0].URL != "http://10.88.1.2:8080" {
		t.Errorf("servers %+v", s)
	}
	if s, ok := d.HTTP.Services["blog-api"]; !ok || s.LoadBalancer.Servers == nil {
		t.Error("a route without backends keeps its (empty) service: Traefik answers 503")
	}
	if len(d.TLS.Certificates) != 1 || d.TLS.Certificates[0].CertFile != "C" {
		t.Errorf("certificates %+v", d.TLS.Certificates)
	}
	// The agent reads the generation back the way Traefik's API shows it.
	if gen, err := LoadedGeneration(d.HTTP.Middlewares[GenerationMiddleware]); err != nil || gen != 7 {
		t.Errorf("generation %d %v", gen, err)
	}
	if _, err := LoadedGeneration([]byte(`{"headers":{}}`)); err == nil {
		t.Error("missing generation accepted")
	}
}
