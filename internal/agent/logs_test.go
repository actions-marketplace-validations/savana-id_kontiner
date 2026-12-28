package agent

import (
	"context"
	"crypto/tls"
	"crypto/x509"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/ca"
	"github.com/savana-id/kontiner/internal/logrelay"
)

func writeLog(t *testing.T, dir string, lines ...string) {
	t.Helper()
	if err := os.MkdirAll(dir, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "console.log"), []byte(strings.Join(lines, "\n")+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

// Two workers answer kt logs for the instances they run; the master merges
// the lines in time order and keeps the newest.
func TestLogsThroughMaster(t *testing.T) {
	l := newLab(t)
	dirs := map[string]string{"w1": t.TempDir(), "w2": t.TempDir()}
	var syncers []*Syncer
	for _, name := range []string{"w1", "w2"} {
		if err := l.join(name, dirs[name], nil); err != nil {
			t.Fatal(err)
		}
		syncers = append(syncers, syncerFor(t, dirs[name], newFakeExec(), nil))
	}
	if phase := l.converge(l.apply("1.0"), syncers...); phase != "Succeeded" {
		t.Fatalf("apply = %s", phase)
	}
	ins, err := l.m.ListInstances()
	if err != nil || len(ins) != 2 {
		t.Fatalf("instances = %v, %v", ins, err)
	}
	for i, in := range ins {
		writeLog(t, filepath.Join(dirs[in.Node], "instances", in.ID, "logs"),
			fmt.Sprintf("2026-01-01T00:00:0%d.000Z stdout: first %d", i, i),
			fmt.Sprintf("2026-01-01T00:00:0%d.000Z stdout: second %d", i+5, i))
	}
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	for _, dir := range dirs {
		m, err := ConnectMaster(dir)
		if err != nil {
			t.Fatal(err)
		}
		go (&LogServer{API: m, Dir: filepath.Join(dir, "instances")}).Run(ctx)
	}

	cert, key, _ := l.m.CA.IssueClient("alice", ca.RoleOperator)
	pair, _ := tls.X509KeyPair(cert, key)
	pool := x509.NewCertPool()
	pool.AddCert(l.m.CA.Cert)
	op := &http.Client{Timeout: 15 * time.Second, Transport: &http.Transport{TLSClientConfig: &tls.Config{
		RootCAs: pool, Certificates: []tls.Certificate{pair}, MinVersion: tls.VersionTLS13}}}
	get := func(query string) (int, api.LogsResponse) {
		t.Helper()
		res, err := op.Get(l.srv.URL + "/api/v1/logs?" + query)
		if err != nil {
			t.Fatal(err)
		}
		defer res.Body.Close()
		var out api.LogsResponse
		_ = json.NewDecoder(res.Body).Decode(&out)
		return res.StatusCode, out
	}

	code, out := get("box=web&limit=3")
	if code != 200 || len(out.Errors) != 0 || len(out.Instances) != 2 {
		t.Fatalf("box: %d %+v", code, out)
	}
	var lines []string
	for _, it := range out.Items {
		lines = append(lines, strings.SplitN(it.Line, " ", 3)[2])
	}
	if got := strings.Join(lines, ","); got != "first 0,first 1,second 0,second 1" {
		t.Errorf("merged lines = %s", got)
	}
	// The limit is per instance: instance 1, whose lines are all newer,
	// does not push instance 0 out.
	_, out = get("box=web&limit=1")
	lines = nil
	for _, it := range out.Items {
		lines = append(lines, strings.SplitN(it.Line, " ", 3)[2])
	}
	if got := strings.Join(lines, ","); got != "second 0,second 1" {
		t.Errorf("limit 1 per instance = %s", got)
	}

	code, out = get("instance=" + ins[0].ID)
	if code != 200 || len(out.Items) != 2 || out.Items[0].Instance != ins[0].ID || out.Items[0].Node != ins[0].Node {
		t.Errorf("instance: %d %+v", code, out)
	}
	code, out = get("workload=web&since=1h") // the lines are from 2026-01-01: all older
	if code != 200 || len(out.Items) != 0 || len(out.Errors) != 0 {
		t.Errorf("since: %d %+v", code, out)
	}
	if code, _ := get("workload=nope"); code != http.StatusNotFound {
		t.Errorf("unknown workload: %d", code)
	}
	if code, _ := get("box=web&workload=web"); code != http.StatusBadRequest {
		t.Errorf("two selectors: %d", code)
	}
	if code, _ := get("box=web&limit=0"); code != http.StatusBadRequest {
		t.Errorf("limit 0: %d", code)
	}

	// A deployer sees only its Boxes, and as if others did not exist.
	dc, dk, _ := l.m.CA.IssueClientFor("ci", ca.RoleDeployer, time.Hour, "other")
	dpair, _ := tls.X509KeyPair(dc, dk)
	op.Transport = &http.Transport{TLSClientConfig: &tls.Config{RootCAs: pool, Certificates: []tls.Certificate{dpair}, MinVersion: tls.VersionTLS13}}
	if code, _ := get("box=web"); code != http.StatusNotFound {
		t.Errorf("deployer of another box: %d", code)
	}

	// A worker cannot pick up another node's requests.
	w1, _ := ConnectMaster(dirs["w1"])
	w1.Node = "w2"
	if _, err := w1.LogRequests(ctx, nil); err == nil || !strings.Contains(err.Error(), "own node") {
		t.Errorf("w1 polled w2's requests: %v", err)
	}
}

func TestAnswer(t *testing.T) {
	dir := t.TempDir()
	now := time.Date(2026, 1, 1, 12, 0, 0, 0, time.UTC)
	writeLog(t, filepath.Join(dir, "a", "logs"),
		"2026-01-01T10:00:00.000Z stdout: old",
		"2026-01-01T11:59:00.000Z stdout: new",
		"2026-01-01T11:59:30.000Z stderr: newer")
	if err := os.MkdirAll(filepath.Join(dir, "quiet", "logs"), 0o700); err != nil {
		t.Fatal(err)
	}
	s := &LogServer{Dir: dir, Now: func() time.Time { return now }}
	rep := s.Answer(logrelay.Request{ID: "r1", Instances: []string{"a", "quiet", "missing", "../a"}, Limit: 10, SinceSeconds: 3600})
	if rep.ID != "r1" || len(rep.Instances) != 4 {
		t.Fatalf("reply = %+v", rep)
	}
	got := map[string]logrelay.InstanceLogs{}
	for _, il := range rep.Instances {
		got[il.Instance] = il
	}
	if a := got["a"]; a.Error != "" || len(a.Lines) != 2 || !strings.HasSuffix(a.Lines[0], "new") {
		t.Errorf("a = %+v", a)
	}
	if q := got["quiet"]; q.Error != "" || len(q.Lines) != 0 {
		t.Errorf("quiet = %+v", q)
	}
	if m := got["missing"]; !strings.Contains(m.Error, "not started") {
		t.Errorf("missing = %+v", m)
	}
	if bad := got["../a"]; bad.Error != "invalid instance ID" || len(bad.Lines) != 0 {
		t.Errorf("traversal = %+v", bad)
	}

	// The newest lines that fit are kept.
	big := strings.Repeat("x", 300<<10)
	writeLog(t, filepath.Join(dir, "b", "logs"),
		"2026-01-01T11:00:00.000Z stdout: "+big,
		"2026-01-01T11:00:01.000Z stdout: "+big,
		"2026-01-01T11:00:02.000Z stdout: "+big,
		"2026-01-01T11:00:03.000Z stdout: tail")
	rep = s.Answer(logrelay.Request{Instances: []string{"b"}, Limit: 10})
	b := rep.Instances[0]
	if !b.Truncated || len(b.Lines) != 3 || !strings.HasSuffix(b.Lines[2], "tail") {
		t.Errorf("b: truncated=%v lines=%d", b.Truncated, len(b.Lines))
	}
}
