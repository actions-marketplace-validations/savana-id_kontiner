package agent

import (
	"bytes"
	"context"
	"io"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/savana-id/kontiner/internal/cluster"
	"github.com/savana-id/kontiner/internal/version"
	"github.com/savana-id/kontiner/internal/volume"
)

// The worker reports the usage of the host and its volumes only to a master that takes it. An
// older master refuses a report with a field that it does not know, so a
// worker that kept sending it would look dead to a master that was rolled
// back.
func TestNodeUsageOnlyWhenTheMasterTakesIt(t *testing.T) {
	var old atomic.Bool
	l := newLabWith(t, func(h http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !old.Load() {
				h.ServeHTTP(w, r)
				return
			}
			if strings.HasSuffix(r.URL.Path, "/status") {
				body, _ := io.ReadAll(r.Body)
				if bytes.Contains(body, []byte(`sage"`)) {
					w.WriteHeader(http.StatusBadRequest)
					io.WriteString(w, `{"error":{"code":"invalid","message":"invalid JSON body: json: unknown field \"usage\""}}`)
					return
				}
				r.Body = io.NopCloser(bytes.NewReader(body))
			}
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, r)
			w.WriteHeader(rec.Code)
			w.Write(bytes.ReplaceAll(rec.Body.Bytes(), []byte(`Usage":true`), []byte(`Usage":false`)))
		})
	})
	dir := t.TempDir()
	if err := l.join("w1", dir, nil); err != nil {
		t.Fatal(err)
	}
	m, err := ConnectMaster(dir)
	if err != nil {
		t.Fatal(err)
	}
	cores, measured := 0.0, true
	store := volume.NewStore(filepath.Join(dir, "volumes"), volume.DirSubvolumer{})
	for _, name := range []string{"data", "plain"} {
		if _, err := store.Create(t.Context(), name, "w1"); err != nil {
			t.Fatal(err)
		}
	}
	vols := &LocalVolumes{Store: store, Node: "w1", Measure: func(name string) (cluster.VolumeUsage, error) {
		if !measured || name == "plain" {
			return cluster.VolumeUsage{}, volume.ErrNoUsage
		}
		return cluster.VolumeUsage{UsedBytes: new(uint64), Unlimited: true}, nil
	}}
	s := &Syncer{API: m, Exec: newFakeExec(), Version: version.Version, Log: io.Discard, Volumes: vols, Host: func() *cluster.NodeUsage {
		if !measured {
			return nil
		}
		return &cluster.NodeUsage{CPUCores: &cores, Capacity: cluster.Resources{CPUMillis: 4000}, DiskBytes: 5}
	}}
	step := func(when string, fails, usage bool) {
		t.Helper()
		if err := s.Sync(context.Background()); (err != nil) != fails {
			t.Fatalf("%s: %v", when, err)
		}
		n, err := l.m.Nodes.Get("w1")
		if err != nil {
			t.Fatal(err)
		}
		if u := n.Usage; (u != nil) != usage || usage && (u.CPUCores == nil || *u.CPUCores != 0 || u.Capacity.CPUMillis != 4000 || u.DiskBytes != 5) {
			t.Errorf("%s: %+v", when, u)
		}
		v, ok := n.VolumeUsage["data"]
		if _, plain := n.VolumeUsage["plain"]; plain || ok != usage || usage && (v.UsedBytes == nil || *v.UsedBytes != 0 || !v.Unlimited) {
			t.Errorf("%s: volumes %+v", when, n.VolumeUsage)
		}
		if len(n.Volumes) != 2 {
			t.Errorf("%s: volumes %v", when, n.Volumes)
		}
	}
	step("before the master asked", false, false)
	step("asked", false, true)
	old.Store(true)
	step("master rolled back", true, true) // refused: the record is the old one
	step("the next report", false, false)
	step("and after", false, false)
	old.Store(false)
	step("master upgraded, not seen yet", false, false)
	step("master upgraded", false, true)
	measured = false
	step("cannot measure", false, false)
}
