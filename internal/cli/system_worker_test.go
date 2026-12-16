package cli

import (
	"context"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/agent"
	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/worker"
)

func TestJoinSystemWorkerAndPlaceSystemBoxes(t *testing.T) {
	e := startAPI(t)
	t.Cleanup(func() { _ = e.m.Close() })
	if code, _, stderr := run("context", "add", "lab", "--server", e.url, "--credentials", e.creds); code != 0 {
		t.Fatal(stderr)
	}
	token, err := e.m.IssueEnrollmentToken(time.Minute)
	if err != nil {
		t.Fatal(err)
	}
	if code, _, _ := run("node", "join", "--data-dir", t.TempDir(), "--server", e.url, "--token", token,
		"--ca-file", filepath.Join(e.creds, "ca.crt"), "--name", cluster.SystemWorkerName); code == 0 {
		t.Fatal("public enrollment claimed the reserved worker name")
	}
	workerDir := t.TempDir()
	join := []string{"master", "join-system-worker", "--data-dir", e.m.DataDir, "--worker-data-dir", workerDir,
		"--server", e.url, "--cpu", "2", "--memory", "2Gi"}
	for range 2 {
		if code, _, stderr := run(join...); code != 0 {
			t.Fatalf("bootstrap: %d %s", code, stderr)
		}
	}
	worker, err := agent.ConnectMaster(workerDir)
	if err != nil {
		t.Fatal(err)
	}
	assignmentList, err := worker.Assignments(context.Background())
	if err != nil {
		t.Fatal(err)
	}
	if err := worker.ReportStatus(context.Background(), api.StatusReport{AgentVersion: e.m.Version,
		Address: "192.0.2.10", ControlPlaneEpoch: assignmentList.ControlPlaneEpoch}); err != nil {
		t.Fatal(err)
	}
	systemNode, err := e.m.Nodes.Get(cluster.SystemWorkerName)
	if err != nil || !systemNode.SystemWorker {
		t.Fatalf("dedicated worker: %+v %v", systemNode, err)
	}
	joinWorker(t, e, "regular-worker")
	now := time.Now()
	if _, err := e.m.ReportStatus("regular-worker", cluster.Report{AgentVersion: e.m.Version, At: now}); err != nil {
		t.Fatal(err)
	}
	for _, box := range []string{"web", "plugin-test"} {
		path := filepath.Join(e.dir, box+".yaml")
		doc := strings.ReplaceAll(cliManifest, "name: web", "name: "+box)
		if err := os.WriteFile(path, []byte(doc), 0o600); err != nil {
			t.Fatal(err)
		}
		if code, _, stderr := run("apply", "-f", path); code != 0 {
			t.Fatal(stderr)
		}
	}
	if err := e.m.Reconcile(now); err != nil {
		t.Fatal(err)
	}
	for node, box := range map[string]string{cluster.SystemWorkerName: "plugin-test", "regular-worker": "web"} {
		assignments, err := e.m.NodeAssignments(node)
		if err != nil || len(assignments) != 1 || assignments[0].Box != box {
			t.Fatalf("node %s: assignments %v, err %v; want Box %s", node, assignments, err, box)
		}
	}
	if _, err := e.m.Nodes.Cordon(cluster.SystemWorkerName); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(e.dir, "monitoring.yaml")
	if err := os.WriteFile(path, []byte(strings.ReplaceAll(cliManifest, "name: web", "name: monitoring")), 0o600); err != nil {
		t.Fatal(err)
	}
	if code, _, stderr := run("apply", "-f", path); code != 0 {
		t.Fatal(stderr)
	}
	if err := e.m.Reconcile(now); err != nil {
		t.Fatal(err)
	}
	if assignments, err := e.m.NodeAssignments("regular-worker"); err != nil || len(assignments) != 1 || assignments[0].Box != "web" {
		t.Fatalf("system Box fell back to a regular node: %+v %v", assignments, err)
	}
}

// A master whose host address changed rejoins its system worker under the
// new URL with the same identity.
func TestJoinSystemWorkerMovesToNewMasterURL(t *testing.T) {
	e := startAPI(t)
	t.Cleanup(func() { _ = e.m.Close() })
	workerDir := t.TempDir()
	join := func(server string) (int, string) {
		code, _, stderr := run("master", "join-system-worker", "--data-dir", e.m.DataDir, "--worker-data-dir", workerDir, "--server", server)
		return code, stderr
	}
	if code, stderr := join(e.url); code != 0 {
		t.Fatalf("bootstrap: %d %s", code, stderr)
	}
	_, before, _, err := worker.LoadIdentity(workerDir)
	if err != nil {
		t.Fatal(err)
	}
	moved := strings.Replace(e.url, "127.0.0.1", "localhost", 1)
	if code, stderr := join(moved); code != 0 {
		t.Fatalf("move: %d %s", code, stderr)
	}
	info, err := agent.LoadCluster(workerDir)
	if err != nil || info.Server != moved || info.NodeName != cluster.SystemWorkerName {
		t.Fatalf("cluster after move: %+v %v", info, err)
	}
	if _, after, _, _ := worker.LoadIdentity(workerDir); string(after) != string(before) {
		t.Fatal("moving the URL reissued the worker certificate")
	}
	conn, err := agent.ConnectMaster(workerDir)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := conn.Assignments(context.Background()); err != nil {
		t.Fatalf("worker cannot reach the master at the new URL: %v", err)
	}
}
