package cli

import (
	"bytes"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestLogsHistory(t *testing.T) {
	const instance = `id"\part`
	for _, tc := range []struct {
		args  []string
		query string
	}{
		{[]string{"logs", "ins", instance}, `{workload=~".+"} | instance="id\"\\part"`},
		{[]string{"logs", "wk", "notes"}, `{workload="notes"}`},
		{[]string{"logs", "notes"}, `{box="notes"}`},
	} {
		server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			query := r.URL.Query()
			if r.URL.Path != "/loki/api/v1/query_range" || query.Get("query") != tc.query ||
				query.Get("limit") != "2" || query.Get("direction") != "backward" || query.Get("start") == "" || query.Get("end") == "" {
				t.Errorf("%v: unexpected request: %s", tc.args, r.URL)
			}
			fmt.Fprint(w, `{"status":"success","data":{"resultType":"streams","result":[
			{"stream":{"worker":"b"},"values":[["2000000000","newest"]]},
			{"stream":{"worker":"a"},"values":[["1000000000","oldest",{"instance":"i1"}]]}
		]}}`)
		}))
		var stdout, stderr bytes.Buffer
		code := Run(append(tc.args, "--loki-url", server.URL, "--limit", "2"), &stdout, &stderr)
		server.Close()
		if code != 0 || stdout.String() != "oldest\nnewest\n" || stderr.Len() != 0 {
			t.Fatalf("%v: code=%d stdout=%q stderr=%q", tc.args, code, &stdout, &stderr)
		}
	}
}

func TestLogTarget(t *testing.T) {
	for _, tc := range []struct {
		args       string
		kind, name string
		bare       bool
		rest       int
	}{
		{"redis", "box", "redis", true, 0},
		{"redis --limit 5", "box", "redis", true, 2},
		{"bx redis", "box", "redis", false, 0},
		{"wk redis", "workload", "redis", false, 0},
		{"workload redis", "workload", "redis", false, 0},
		{"wl redis", "workload", "redis", false, 0},
		{"ins redis-redis-1", "instance", "redis-redis-1", false, 0},
		{"instance redis-redis-1 --since 5m", "instance", "redis-redis-1", false, 2},
		{"wk --limit 5", "box", "wk", true, 2}, // a Box named wk
		{"--local-dir /x", "", "", false, 2},
	} {
		kind, name, bare, rest := logTarget(strings.Fields(tc.args))
		if kind != tc.kind || name != tc.name || bare != tc.bare || len(rest) != tc.rest {
			t.Errorf("%q: %s %s %v %v", tc.args, kind, name, bare, rest)
		}
	}
}

func TestLogsOutageAllowsExplicitLocalRead(t *testing.T) {
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.WriteHeader(http.StatusServiceUnavailable)
	}))
	defer server.Close()
	var stdout, stderr bytes.Buffer
	code := Run([]string{"logs", "notes", "--loki-url", server.URL}, &stdout, &stderr)
	if code != 1 || stdout.Len() != 0 || !strings.Contains(stderr.String(), "--local-dir") {
		t.Fatalf("expected outage diagnostic, code=%d stdout=%q stderr=%q", code, &stdout, &stderr)
	}

	dir := t.TempDir()
	now := time.Now().UTC().Add(-time.Minute)
	line := now.Format(time.RFC3339Nano) + " stdout: retained\n"
	old := now.Add(-2*time.Hour).Format(time.RFC3339Nano) + " stderr: old\n"
	for name, contents := range map[string]string{"console.log": line, "console.log.2": old} {
		if err := os.WriteFile(filepath.Join(dir, name), []byte(contents), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	stdout.Reset()
	stderr.Reset()
	code = Run([]string{"logs", "--local-dir", dir, "--since", "1h"}, &stdout, &stderr)
	if code != 0 || stdout.String() != line || stderr.Len() != 0 {
		t.Fatalf("local read: code=%d stdout=%q stderr=%q", code, &stdout, &stderr)
	}
}

func TestLogsWithoutServer(t *testing.T) {
	t.Setenv("KONTINER_LOKI_URL", "")
	t.Setenv("KONTINER_CONFIG", filepath.Join(t.TempDir(), "none.json"))
	var stdout, stderr bytes.Buffer
	if code := Run([]string{"logs", "redis"}, &stdout, &stderr); code != 4 || !strings.Contains(stderr.String(), "context add") {
		t.Fatalf("exit %d: %s", code, &stderr)
	}
	if code := Run([]string{"logs"}, &stdout, &stderr); code != 2 {
		t.Fatalf("no name: exit %d", code)
	}
}
