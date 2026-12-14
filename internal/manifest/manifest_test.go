package manifest

import (
	"errors"
	"os"
	"strings"
	"testing"
	"time"
)

func parseFile(t *testing.T, path string) *Bundle {
	t.Helper()
	f, err := os.Open(path)
	if err != nil {
		t.Fatal(err)
	}
	defer f.Close()
	b, err := Parse(f)
	if err != nil {
		t.Fatalf("%s: %v", path, err)
	}
	return b
}

// The manifests shipped in docs and examples must stay valid.
func TestShippedManifestsParse(t *testing.T) {
	notes := parseFile(t, "testdata/notes.yaml") // extracted from docs/deploy-box.md
	if notes.Box != "notes" || len(notes.Workloads) != 1 || len(notes.Services) != 1 || len(notes.Ingresses) != 1 ||
		len(notes.Volumes) != 1 || notes.Workloads[0].Spec.Scaling.Mode != "verticalRecommend" {
		t.Errorf("notes = %+v", notes)
	}
	obs := parseFile(t, "../../examples/observability/box.yaml")
	if obs.Box != "observability" || len(obs.Workloads) != 2 || len(obs.Volumes) != 2 {
		t.Errorf("observability = %+v", obs)
	}
}

const head = "apiVersion: kontiner.io/v1alpha1\n"

func box(members string) string {
	return head + "kind: Box\nmetadata: {name: app}\nspec:\n  members:\n" + members
}

func workload(name, extra string) string {
	return "---\n" + head + "kind: Workload\nmetadata: {name: " + name + "}\nspec:\n  image: registry.lab.example/app:1\n  replicas: 2\n" +
		"  resources: {requests: {cpu: 100m, memory: 64Mi}}\n" + extra
}

func expectProblem(t *testing.T, name, doc, want string) {
	t.Helper()
	_, err := Parse(strings.NewReader(doc))
	if !errors.Is(err, ErrInvalid) {
		t.Errorf("%s: err = %v, want invalid", name, err)
		return
	}
	if !strings.Contains(err.Error(), want) {
		t.Errorf("%s: %q not in:\n%v", name, want, err)
	}
}

func TestRejections(t *testing.T) {
	m := "    - {kind: Workload, name: web}\n"
	cases := []struct{ name, doc, want string }{
		{"typo field", box(m) + workload("web", "  replica: 3\n"), "field replica not found"},
		{"bad user", box(m) + workload("web", "  user: \"redis; rm\"\n"), "user \"redis; rm\" must be"},
		{"typo in box", head + "kind: Box\nmetadata: {name: app}\nspec: {member: []}\n", "field member not found"},
		{"bad version", strings.Replace(box(m)+workload("web", ""), "v1alpha1", "v9", 1), "apiVersion must be"},
		{"bad name", box(m) + strings.Replace(workload("web", ""), "name: web", "name: Web_1", 1), "lowercase DNS label"},
		{"no box", workload("web", "")[4:], "no Box document"},
		{"two boxes", box(m) + "---\n" + strings.Replace(box(m), "name: app", "name: other", 1) + workload("web", ""), "exactly one Box"},
		{"box not first", workload("web", "")[4:] + "---\n" + box(m), "must be the first document"},
		{"member without doc", box(m+"    - {kind: Service, name: web}\n") + workload("web", ""), "Service/web has no document"},
		{"doc not member", box(m) + workload("web", "") + workload("api", ""), "Workload/api has a document but is not a member"},
		{"volume doc", box(m) + "---\n" + head + "kind: Volume\nmetadata: {name: data}\nspec: {}\n" + workload("web", ""), "apply creates it"},
		{"unknown kind", box(m) + "---\n" + head + "kind: Deployment\nmetadata: {name: x}\nspec: {}\n" + workload("web", ""), "unknown kind"},
		{"duplicate", box(m) + workload("web", "") + workload("web", ""), "duplicate document"},
		{"image", box(m) + strings.Replace(workload("web", ""), "registry.lab.example/app:1", "UPPER/app", 1), "image"},
		{"no request", box(m) + strings.Replace(workload("web", ""), "cpu: 100m, ", "", 1), "requests.cpu is required"},
		{"limit below request", box(m) + workload("web", "    limits: {}\n")[:0] + strings.Replace(workload("web", ""), "{requests: {cpu: 100m, memory: 64Mi}}", "{requests: {cpu: 100m, memory: 64Mi}, limits: {cpu: 50m}}", 1), "limits.cpu"},
		{"volume not member", box(m) + workload("web", "  volumes: [{name: data, mountPath: /data}]\n"), "not a member of this Box"},
		{"stateful replicas", box(m+"    - {kind: Volume, name: data}\n") + workload("web", "  volumes: [{name: data, mountPath: /data}]\n"), "single-writer"},
		{"relative mount", box(m+"    - {kind: Volume, name: data}\n") + strings.Replace(workload("web", "  volumes: [{name: data, mountPath: ../etc}]\n"), "replicas: 2", "replicas: 1", 1), "absolute path"},
		{"secret ref", box(m) + workload("web", "  secrets: [{ref: '../x', mountPath: /run/s}]\n"), "Vault path"},
		{"hpa stateful", box(m+"    - {kind: Volume, name: data}\n") + strings.Replace(workload("web", "  volumes: [{name: data, mountPath: /data}]\n  scaling: {mode: horizontal, minReplicas: 1, maxReplicas: 3, targetCPUUtilization: 0.6}\n"), "replicas: 2", "replicas: 1", 1), "stateless"},
		{"hpa fields in manual", box(m) + workload("web", "  scaling: {mode: manual, maxReplicas: 3}\n"), "apply only to scaling mode horizontal"},
		{"bad mode", box(m) + workload("web", "  scaling: {mode: auto}\n"), "scaling.mode"},
		{"service ref", box(m+"    - {kind: Service, name: web}\n") + workload("web", "") + "---\n" + head + "kind: Service\nmetadata: {name: web}\nspec: {workload: other, protocol: http, port: 80, targetPort: 8080}\n", `workload "other" is not in this Box`},
		{"nodePort range", box(m+"    - {kind: Service, name: web}\n") + workload("web", "") + "---\n" + head + "kind: Service\nmetadata: {name: web}\nspec: {workload: web, protocol: tcp, port: 80, targetPort: 8080, type: NodePort, nodePort: 8080}\n", "nodePort 8080 must be 30000-32767"},
		{"nodePort without type", box(m+"    - {kind: Service, name: web}\n") + workload("web", "") + "---\n" + head + "kind: Service\nmetadata: {name: web}\nspec: {workload: web, protocol: tcp, port: 80, targetPort: 8080, nodePort: 30001}\n", "nodePort needs type: NodePort"},
		{"service type", box(m+"    - {kind: Service, name: web}\n") + workload("web", "") + "---\n" + head + "kind: Service\nmetadata: {name: web}\nspec: {workload: web, protocol: tcp, port: 80, targetPort: 8080, type: LoadBalancer}\n", "type must be NodePort"},
		{"nodePort twice", box(m+"    - {kind: Service, name: web}\n    - {kind: Service, name: web2}\n") + workload("web", "") +
			"---\n" + head + "kind: Service\nmetadata: {name: web}\nspec: {workload: web, protocol: tcp, port: 80, targetPort: 8080, type: NodePort, nodePort: 30001}\n" +
			"---\n" + head + "kind: Service\nmetadata: {name: web2}\nspec: {workload: web, protocol: tcp, port: 81, targetPort: 8081, type: NodePort, nodePort: 30001}\n", "nodePort 30001 is also used by Service"},
		{"privileged port", box(m+"    - {kind: Service, name: web}\n") + workload("web", "") + "---\n" + head + "kind: Service\nmetadata: {name: web}\nspec: {workload: web, protocol: http, port: 80, targetPort: 80}\n", "privileged"},
		{"ingress host", box(m+"    - {kind: Service, name: web}\n    - {kind: Ingress, name: web}\n") + workload("web", "") +
			"---\n" + head + "kind: Service\nmetadata: {name: web}\nspec: {workload: web, protocol: http, port: 80, targetPort: 8080}\n" +
			"---\n" + head + "kind: Ingress\nmetadata: {name: web}\nspec: {host: 'bad host', path: /, service: web, tlsRef: kv/ingress/web}\n", "Ingress"},
		{"relative file", box(m) + workload("web", "  files: [{path: etc/app.conf, content: x}]\n"), "unique, clean absolute path"},
		{"dotdot file", box(m) + workload("web", "  files: [{path: /etc/../x, content: x}]\n"), "unique, clean absolute path"},
		{"duplicate file", box(m) + workload("web", "  files: [{path: /etc/a, content: x}, {path: /etc/a, content: y}]\n"), "unique, clean absolute path"},
		{"file in volume", box(m+"    - {kind: Volume, name: data}\n") + strings.Replace(workload("web", "  volumes: [{name: data, mountPath: /data}]\n  files: [{path: /data/x.conf, content: x}]\n"), "replicas: 2", "replicas: 1", 1), "inside the mount at /data"},
		{"files too big", box(m) + workload("web", "  files: [{path: /etc/a, content: '"+strings.Repeat("x", MaxFileBytes+1)+"'}]\n"), "files total"},
		{"not yaml", "{{{", "document 1"},
	}
	for _, c := range cases {
		expectProblem(t, c.name, c.doc, c.want)
	}
}

func TestAllProblemsReported(t *testing.T) {
	doc := box("    - {kind: Workload, name: web}\n") + strings.Replace(workload("web", "  scaling: {mode: auto}\n"), "cpu: 100m, ", "", 1)
	_, err := Parse(strings.NewReader(doc))
	var e *Error
	if !errors.As(err, &e) || len(e.Problems) < 2 {
		t.Errorf("want several problems at once, got %v", err)
	}
}

func TestSizeLimit(t *testing.T) {
	big := box("    - {kind: Workload, name: web}\n") + "# " + strings.Repeat("x", MaxBytes)
	expectProblem(t, "too big", big, "larger than")
}

func TestRolloutPolicy(t *testing.T) {
	m := "    - {kind: Workload, name: web}\n"
	b, err := Parse(strings.NewReader(box(m) + workload("web", "")))
	if err != nil {
		t.Fatal(err)
	}
	w := b.Workloads[0].Spec
	if w.Rollout.Surge() != 1 || w.Rollout.Unavailable() != 0 || w.Deadline() != DefaultProgressDeadline {
		t.Errorf("defaults: %d %d %s", w.Rollout.Surge(), w.Rollout.Unavailable(), w.Deadline())
	}
	b, _ = Parse(strings.NewReader(box(m) + workload("web", "  rollout: {maxSurge: 0, maxUnavailable: 1}\n  progressDeadline: 3m\n")))
	if w := b.Workloads[0].Spec; w.Rollout.Surge() != 0 || w.Rollout.Unavailable() != 1 || w.Deadline() != 3*time.Minute {
		t.Errorf("explicit: %+v", w.Rollout)
	}
	expectProblem(t, "both zero", box(m)+workload("web", "  rollout: {maxSurge: 0, maxUnavailable: 0}\n"), "cannot both be 0")
	expectProblem(t, "too unavailable", box(m)+workload("web", "  rollout: {maxUnavailable: 3}\n"), "must not exceed replicas")
	expectProblem(t, "deadline", box(m)+workload("web", "  progressDeadline: 5s\n"), "progressDeadline")
	expectProblem(t, "stateful rollout", box(m+"    - {kind: Volume, name: data}\n")+strings.Replace(workload("web", "  volumes: [{name: data, mountPath: /d}]\n  rollout: {maxSurge: 1}\n"), "replicas: 2", "replicas: 1", 1), "do not apply")
}
