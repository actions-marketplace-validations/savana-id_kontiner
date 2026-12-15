package agent

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"

	"github.com/savana-id/kontiner/internal/api"
	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/master"
)

// fakeLoki records pushed lines with their stream labels.
type fakeLoki struct {
	mu    sync.Mutex
	lines []string
}

func (f *fakeLoki) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	var body struct {
		Streams []struct {
			Stream map[string]string `json:"stream"`
			Values [][]any           `json:"values"`
		} `json:"streams"`
	}
	raw, _ := io.ReadAll(r.Body)
	if r.URL.Path != "/loki/api/v1/push" || json.Unmarshal(raw, &body) != nil {
		http.Error(w, "bad push", 400)
		return
	}
	f.mu.Lock()
	for _, s := range body.Streams {
		for _, v := range s.Values {
			f.lines = append(f.lines, s.Stream["box"]+"/"+s.Stream["workload"]+"@"+s.Stream["worker"]+" "+v[1].(string))
		}
	}
	f.mu.Unlock()
	w.WriteHeader(http.StatusNoContent)
}

func (f *fakeLoki) got() []string {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]string(nil), f.lines...)
}

func TestLogShipper(t *testing.T) {
	loki := &fakeLoki{}
	srv := httptest.NewServer(loki)
	defer srv.Close()
	dir := t.TempDir()
	logs := filepath.Join(dir, "web-1", "logs")
	writeLog(t, logs, "2026-01-01T00:00:00.000Z stdout: one", "2026-01-01T00:00:01.000Z stderr: two")
	s := &LogShipper{Dir: dir, Node: "w1"}
	a := master.Assignment{Assignment: cluster.Assignment{InstanceID: "web-1"}, Box: "shop", Workload: "web", RevisionNum: 3}
	b := master.Assignment{Assignment: cluster.Assignment{InstanceID: "not-started"}, Box: "shop", Workload: "web"}
	ctx := context.Background()

	// No Loki in the cluster: nothing is shipped.
	s.Update(api.AssignmentList{Items: []master.Assignment{a, b}})
	if err := s.Ship(ctx); err != nil || len(loki.got()) != 0 {
		t.Fatalf("without a sink: %v %v", err, loki.got())
	}
	s.Update(api.AssignmentList{Items: []master.Assignment{a, b}, Logs: &api.LogSink{LokiNodePort: 30310}})
	s.Endpoint = srv.URL // the test's Loki stands in for 127.0.0.1:30310
	if err := s.Ship(ctx); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(loki.got(), "|"); !strings.Contains(got, "shop/web@w1") || !strings.Contains(got, "one") || !strings.Contains(got, "two") {
		t.Fatalf("pushed: %s", got)
	}
	// The checkpoint keeps what was sent; only new lines go next round.
	if err := s.Ship(ctx); err != nil || len(loki.got()) != 2 {
		t.Fatalf("second round: %v %v", err, loki.got())
	}
	f, _ := os.OpenFile(filepath.Join(logs, "console.log"), os.O_APPEND|os.O_WRONLY, 0)
	f.WriteString("2026-01-01T00:00:02.000Z stdout: three\n")
	f.Close()
	if err := s.Ship(ctx); err != nil || len(loki.got()) != 3 || !strings.Contains(loki.got()[2], "three") {
		t.Fatalf("new line: %v %v", err, loki.got())
	}
}
