package monitoring

import (
	"bytes"
	"reflect"
	"slices"
	"strings"
	"testing"

	"github.com/savana-id/kontiner/internal/manifest"
)

func TestManifest(t *testing.T) {
	raw, err := Manifest(Options{GrafanaPassword: "s3cret", GrafanaPort: 30300, LokiPort: 30310,
		MasterURL: "https://10.0.0.5:9443", CA: "CA", Cert: "CERT", Key: "KEY"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := manifest.Parse(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if b.Box != "monitoring" || len(b.Workloads) != 3 || len(b.Services) != 3 || len(b.Volumes) != 3 {
		t.Fatalf("bundle: %+v", b)
	}
	ports := map[string]int{}
	for _, s := range b.Services {
		ports[s.Name] = s.Spec.NodePort
	}
	if ports["grafana"] != 30300 || ports["loki"] != 30310 || ports["prometheus"] != 0 {
		t.Errorf("node ports: %v", ports)
	}
	if got := GrafanaPassword(FileContent(*b, "grafana", GrafanaINI)); got != "s3cret" {
		t.Errorf("password read back: %q", got)
	}
	if FileContent(*b, "prometheus", PrometheusKey) != "KEY" {
		t.Error("monitoring key not mounted")
	}
	prom := FileContent(*b, "prometheus", "/etc/prometheus/prometheus.yml")
	if !strings.Contains(prom, `"10.0.0.5:9443"`) || !strings.Contains(prom, "job_name: kontiner") {
		t.Errorf("prometheus config:\n%s", prom)
	}
	if ds := FileContent(*b, "grafana", "/etc/grafana/provisioning/datasources/kontiner.yml"); !strings.Contains(ds, "http://loki.monitoring:3100") {
		t.Errorf("datasources:\n%s", ds)
	}
	dash := 0
	for _, w := range b.Workloads {
		for _, f := range w.Spec.Files {
			if strings.HasPrefix(f.Path, "/etc/grafana/dashboards/kontiner/") {
				dash++
			}
		}
	}
	if dash < 7 {
		t.Errorf("%d dashboards provisioned", dash)
	}
	if FileContent(*b, "grafana", "/etc/grafana/dashboards/kontiner/kontiner-vault-demo.json") == "" {
		t.Error("Vault demo dashboard not provisioned")
	}
	// Same input, same manifest: re-running setup is a no-op apply.
	again, _ := Manifest(Options{GrafanaPassword: "s3cret", GrafanaPort: 30300, LokiPort: 30310,
		MasterURL: "https://10.0.0.5:9443", CA: "CA", Cert: "CERT", Key: "KEY"})
	if !bytes.Equal(raw, again) {
		t.Error("manifest is not deterministic")
	}
}

func TestManifestWithoutMaster(t *testing.T) {
	raw, err := Manifest(Options{GrafanaPassword: "pw"})
	if err != nil {
		t.Fatal(err)
	}
	if bytes.Contains(raw, []byte("job_name: kontiner")) {
		t.Error("scrapes the master without an identity")
	}
	for _, o := range []Options{
		{GrafanaPassword: ""},
		{GrafanaPassword: "a\nb"},
		{GrafanaPassword: "pw", MasterURL: "http://10.0.0.5:9443", CA: "x", Cert: "x", Key: "x"},
		{GrafanaPassword: "pw", MasterURL: "https://10.0.0.5:9443"},
	} {
		if _, err := Manifest(o); err == nil {
			t.Errorf("accepted %+v", o)
		}
	}
}

func TestManifestGrafanaIngress(t *testing.T) {
	raw, err := Manifest(Options{GrafanaPassword: "pw", GrafanaHost: "Grafana.Lab.Example"})
	if err != nil {
		t.Fatal(err)
	}
	b, err := manifest.Parse(bytes.NewReader(raw))
	if err != nil {
		t.Fatal(err)
	}
	if len(b.Ingresses) != 1 {
		t.Fatalf("ingresses: %+v", b.Ingresses)
	}
	in := b.Ingresses[0]
	if in.Name != GrafanaIngress || in.Spec.Host != "grafana.lab.example" || in.Spec.Path != "/" ||
		in.Spec.Service != "grafana" || in.Spec.TLSRef != DefaultGrafanaTLSRef {
		t.Errorf("ingress: %+v", in)
	}
	raw, err = Manifest(Options{GrafanaPassword: "pw", GrafanaHost: "grafana.lab.example", GrafanaTLSRef: "my-cert"})
	if err != nil {
		t.Fatal(err)
	}
	if b, _ = manifest.Parse(bytes.NewReader(raw)); b.Ingresses[0].Spec.TLSRef != "my-cert" {
		t.Errorf("tlsRef: %+v", b.Ingresses[0])
	}
	if raw, _ = Manifest(Options{GrafanaPassword: "pw"}); bytes.Contains(raw, []byte("kind: Ingress")) {
		t.Error("Ingress without a host")
	}
	for _, o := range []Options{
		{GrafanaPassword: "pw", GrafanaHost: "bad host"},
		{GrafanaPassword: "pw", GrafanaHost: "grafana.lab.example", GrafanaTLSRef: "a/b"},
	} {
		if _, err := Manifest(o); err == nil {
			t.Errorf("accepted %+v", o)
		}
	}
}

// Sharing Prometheus changes its Service only: no instance restarts, and
// nothing else of the Box opens up.
func TestSharePrometheus(t *testing.T) {
	bundle := func(client string) *manifest.Bundle {
		t.Helper()
		raw, err := Manifest(Options{GrafanaPassword: "pw", PrometheusClient: client})
		if err != nil {
			t.Fatal(err)
		}
		b, err := manifest.Parse(bytes.NewReader(raw))
		if err != nil {
			t.Fatal(err)
		}
		return b
	}
	private, shared := bundle(""), bundle("portal")
	if got := PrometheusClients(*private); len(got) != 0 {
		t.Errorf("shared by default with %v", got)
	}
	if got := PrometheusClients(*shared); !slices.Equal(got, []string{"portal"}) {
		t.Errorf("shared with %v", got)
	}
	if !reflect.DeepEqual(private.Workloads, shared.Workloads) {
		t.Error("sharing changes a workload")
	}
	for _, s := range shared.Services {
		if s.Name == PrometheusService && s.Spec.Type != "" && s.Spec.Type != "ClusterIP" {
			t.Errorf("Prometheus has type %s", s.Spec.Type)
		}
		if s.Name != PrometheusService && len(s.Spec.ShareWith) != 0 {
			t.Errorf("%s is shared too", s.Name)
		}
	}
}
