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
	server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		query := r.URL.Query()
		if r.URL.Path != "/loki/api/v1/query_range" || query.Get("query") != `{workload="notes"} | instance="id\"\\part"` ||
			query.Get("limit") != "2" || query.Get("direction") != "backward" || query.Get("start") == "" || query.Get("end") == "" {
			t.Errorf("unexpected request: %s", r.URL)
		}
		fmt.Fprint(w, `{"status":"success","data":{"resultType":"streams","result":[
			{"stream":{"worker":"b"},"values":[["2000000000","newest"]]},
			{"stream":{"worker":"a"},"values":[["1000000000","oldest",{"instance":"i1"}]]}
		]}}`)
	}))
	defer server.Close()

	var stdout, stderr bytes.Buffer
	code := Run([]string{"logs", "notes", "--loki-url", server.URL, "--limit", "2", "--instance", instance}, &stdout, &stderr)
	if code != 0 || stdout.String() != "oldest\nnewest\n" || stderr.Len() != 0 {
		t.Fatalf("code=%d stdout=%q stderr=%q", code, &stdout, &stderr)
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
