package cli

import (
	"bytes"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/deploy"
	"github.com/savana-id/kontiner/internal/manifest"
	"github.com/savana-id/kontiner/internal/operation"
)

func TestHubImage(t *testing.T) {
	digest := "sha256:" + strings.Repeat("a", 64)
	for in, want := range map[string]string{
		"nginx":                       "docker.io/library/nginx:latest",
		"nginx:1.27":                  "docker.io/library/nginx:1.27",
		"docker.io/nginx":             "docker.io/library/nginx:latest",
		"grafana/loki:3":              "docker.io/grafana/loki:3",
		"ghcr.io/acme/api:1":          "ghcr.io/acme/api:1",
		"registry.lab.example:5000/a": "registry.lab.example:5000/a:latest",
		"nginx@" + digest:             "docker.io/library/nginx@" + digest,
	} {
		if got, err := hubImage(in); err != nil || got != want {
			t.Errorf("%s: %q, %v; want %q", in, got, err, want)
		}
	}
}

func TestRunPrint(t *testing.T) {
	// Flags on every side of the names, and arguments that look like flags.
	code, out, stderr := run("run", "--replicas", "2", "acme/api:1", "-e", "MODE=a=b", "api", "--port", "8080", "--print", "--", "serve", "--port", "1")
	if code != 0 {
		t.Fatalf("%d %s", code, stderr)
	}
	b, err := manifest.Parse(bytes.NewReader([]byte(out)))
	if err != nil {
		t.Fatal(err)
	}
	if b.Box != "api" || len(b.Workloads) != 1 || len(b.Services) != 1 {
		t.Fatalf("bundle: %+v", b)
	}
	w, s := b.Workloads[0].Spec, b.Services[0].Spec
	if w.Image != "docker.io/acme/api:1" || w.Replicas != 2 || strings.Join(w.Args, " ") != "serve --port 1" ||
		len(w.Env) != 1 || w.Env[0] != (manifest.EnvVar{Name: "MODE", Value: "a=b"}) {
		t.Errorf("workload: %+v", w)
	}
	if _, on := w.Autoscale(); on {
		t.Error("the replica count is not fixed")
	}
	if s.Type != manifest.ServiceTypeNodePort || s.TargetPort != 8080 || s.NodePort != 0 {
		t.Errorf("service: %+v", s)
	}
	if _, out, _ := run("run", "nginx", "web", "--print"); strings.Contains(out, "kind: Service") {
		t.Error("a Service without --port")
	}
}

func TestRunInvalid(t *testing.T) {
	for want, args := range map[string][]string{
		"Usage":             {"nginx"},
		"Usage: kt run":     {"nginx", "web", "extra"},
		"invalid Box name":  {"web", "nginx:latest"},
		"needs --port":      {"nginx", "web", "--node-port", "30080"},
		"is privileged":     {"nginx", "web", "--port", "80"},
		"NAME=VALUE":        {"nginx", "web", "-e", "MODE"},
		"must be registry/": {"NGINX", "web"},
	} {
		if code, _, stderr := run(append([]string{"run"}, args...)...); code != deploy.ExitInvalid || !strings.Contains(stderr, want) {
			t.Errorf("%v: %d %q, want %q", args, code, stderr, want)
		}
	}
}

func TestRunCreatesOnly(t *testing.T) {
	e := startAPI(t)
	defer func(p time.Duration) { pollInterval = p }(pollInterval)
	pollInterval = 10 * time.Millisecond
	if code, _, stderr := run("context", "add", "lab", "--server", e.url, "--credentials", e.creds); code != 0 {
		t.Fatal(stderr)
	}
	joinWorker(t, e, "w1")
	done := make(chan struct{})
	go func() { // stands in for the controller
		defer close(done)
		for i := 0; i < 500; i++ {
			if st, err := e.m.GetBoxStatus("web"); err == nil && st.LastOperation != "" {
				e.m.Operations.Advance(st.LastOperation, operation.Running, "")
				e.m.Operations.Advance(st.LastOperation, operation.Succeeded, "")
				return
			}
			time.Sleep(10 * time.Millisecond)
		}
	}()
	code, out, stderr := run("run", "nginx", "web", "--port", "8080", "--node-port", "30080", "--timeout", "10s")
	<-done
	if code != 0 || !strings.Contains(out, "docker.io/library/nginx:latest") || !strings.Contains(out, ":30080") || !strings.Contains(out, "kt logs web") {
		t.Fatalf("run: %d %s %s", code, out, stderr)
	}
	code, _, stderr = run("run", "redis", "web")
	if code != deploy.ExitConflict || !strings.Contains(stderr, "already exists") {
		t.Errorf("existing Box: %d %s", code, stderr)
	}
	st, err := e.m.GetBoxStatus("web")
	if err != nil || st.Bundle.Workloads[0].Spec.Image != "docker.io/library/nginx:latest" {
		t.Errorf("the existing Box changed: %+v %v", st, err)
	}
}
