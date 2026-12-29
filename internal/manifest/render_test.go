package manifest

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

const everything = `apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: shop}
spec:
  members:
    - {kind: Service, name: web}
    - {kind: Workload, name: web}
    - {kind: Workload, name: db}
    - {kind: CronJob, name: clean}
    - {kind: Volume, name: data}
    - {kind: Ingress, name: web}
    - {kind: ExternalSecret, name: keys}
    - {kind: ExternalConfig, name: settings}
    - {kind: Backup, name: nightly}
---
apiVersion: backup.example.io/v1
kind: Backup
metadata: {name: nightly}
spec: {keep: 12345678901234567, ratio: 1.50, when: "0123", off: "no", list: [1, {a: null}], text: "a\nb"}
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: web}
spec:
  image: registry.lab.example/web:1
  replicas: 0
  command: ["sh", "-c", "echo 'x: y' # not a comment"]
  user: "1000:1000"
  resources: {requests: {cpu: 500m, memory: 64Mi}, limits: {memory: "128Mi", pids: 20}}
  env: [{name: EMPTY, value: ""}, {name: NUMBER, value: "012"}, {name: YES, value: "yes"}, {name: LINES, value: "a\n  b\n\n"}, {name: TAB, value: "\tx "}]
  files: [{path: /etc/app.conf, content: "key = 1\r\nemoji = \U0001F600\n---\nlast"}]
  secretEnvFrom: [{ref: keys}]
  configs: [{ref: settings, mountPath: /etc/settings}]
  readiness: {path: /ready, port: 8080}
  rollout: {maxSurge: 0, maxUnavailable: 1}
  progressDeadline: 3m
  restartedAt: "2026-12-01T10:00:00Z"
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: {name: db}
spec:
  image: registry.lab.example/db:1
  replicas: 1
  resources: {requests: {cpu: "1", memory: 1Gi}}
  volumes: [{name: data, mountPath: /data}]
  scaling: {mode: manual}
---
apiVersion: kontiner.io/v1alpha1
kind: CronJob
metadata: {name: clean}
spec:
  schedule: "*/5 * * * *"
  history: 0
  job:
    image: registry.lab.example/web:1
    resources: {requests: {cpu: 100m, memory: 64Mi}}
---
apiVersion: kontiner.io/v1alpha1
kind: Service
metadata: {name: web}
spec: {workload: web, protocol: http, port: 80, targetPort: 8080, shareWith: ["*"]}
---
apiVersion: kontiner.io/v1alpha1
kind: Ingress
metadata: {name: web}
spec: {host: shop.lab.example, path: /, service: web, tlsRef: shop-tls}
---
apiVersion: kontiner.io/v1alpha1
kind: ExternalSecret
metadata: {name: keys}
spec: {}
---
apiVersion: kontiner.io/v1alpha1
kind: ExternalConfig
metadata: {name: settings}
spec: {vaultPath: shop/settings}
`

func parse(t *testing.T, doc string) *Bundle {
	t.Helper()
	b, err := Parse(strings.NewReader(doc))
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestRender(t *testing.T) {
	docs := map[string]string{"everything": everything}
	files, _ := filepath.Glob("../../scripts/samples/*.yaml")
	for _, f := range append(files, "testdata/notes.yaml") {
		raw, err := os.ReadFile(f)
		if err != nil {
			t.Fatal(err)
		}
		docs[f] = string(raw)
	}
	for name, doc := range docs {
		b := parse(t, doc)
		out, err := Render(b)
		if err != nil {
			t.Errorf("%s: %v", name, err)
			continue
		}
		want, _ := json.Marshal(b)
		got, _ := json.Marshal(parse(t, string(out)))
		if string(want) != string(got) {
			t.Errorf("%s:\n%s\n%s", name, want, got)
		}
		if strings.Contains(string(out), `mode: ""`) || strings.Contains(string(out), "null\n") && name != "everything" {
			t.Errorf("%s: writes what nobody set:\n%s", name, out)
		}
	}
}

// What the master added is not in the manifest: above all the contents of
// Configs and anything of a Secret.
func TestRenderLeavesOutWhatIsNotWritten(t *testing.T) {
	b := parse(t, everything)
	b.Workloads[0].Spec.ConfigFiles = []File{{"/etc/settings/key", "resolved-content"}}
	b.Workloads[0].Spec.ConfigEnv = []EnvVar{{"FROM_CONFIG", "resolved-value"}}
	b.Workloads[0].Spec.SecretVersions = map[string]string{"keys": "fingerprint"}
	b.Workloads = append(b.Workloads, Named[WorkloadSpec]{"agent-x", b.Workloads[1].Spec})
	b.Members = append(b.Members, Member{"Workload", "agent-x"})
	b.Agents = []AgentRef{{"x", "agent-x"}}
	out, err := Render(b)
	if err != nil {
		t.Fatal(err)
	}
	for _, no := range []string{"resolved", "fingerprint", "FROM_CONFIG", "agent-x"} {
		if strings.Contains(string(out), no) {
			t.Errorf("%q is in the manifest", no)
		}
	}
	if !strings.Contains(string(out), "ref: keys") {
		t.Error("the reference to the Secret is missing")
	}
	if len(b.Agents) != 1 || b.Workloads[0].Spec.ConfigEnv == nil {
		t.Error("Render changed its argument")
	}
}

// A Bundle that no manifest can say is refused, not shortened.
func TestRenderRefuses(t *testing.T) {
	b := parse(t, everything)
	b.Workloads[0].Spec.Image = ""
	if _, err := Render(b); !errors.Is(err, ErrNotRenderable) {
		t.Errorf("not valid any more: %v", err)
	}
	b = parse(t, everything)
	b.Volumes = nil // not what its members say
	if _, err := Render(b); !errors.Is(err, ErrNotRenderable) {
		t.Errorf("inconsistent: %v", err)
	}
}
