package main

import (
	"context"
	"encoding/json"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/savana-id/kontiner/sdk"
)

func TestSpecDurations(t *testing.T) {
	every, timeout, err := Spec{URL: "http://web"}.durations()
	if err != nil || every != 30*time.Second || timeout != 5*time.Second {
		t.Fatalf("defaults: %v %v %v", every, timeout, err)
	}
	for _, s := range []Spec{{Every: "500ms"}, {Every: "soon"}, {Every: "10s", Timeout: "20s"}, {Timeout: "-1s"}} {
		if _, _, err := s.durations(); err == nil {
			t.Errorf("%+v accepted", s)
		}
	}
}

func TestProbe(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch r.URL.Path {
		case "/ok":
		case "/moved":
			http.Redirect(w, r, "/elsewhere", http.StatusFound)
		case "/slow":
			time.Sleep(200 * time.Millisecond)
		default:
			http.Error(w, "no", http.StatusServiceUnavailable)
		}
	}))
	defer srv.Close()
	c := newChecker(nil, nil).client
	ctx := context.Background()
	for path, up := range map[string]bool{"/ok": true, "/moved": true, "/broken": false} {
		if st := probe(ctx, c, srv.URL+path, time.Second); st.Up != up || st.CheckedAt.IsZero() {
			t.Errorf("%s: %+v", path, st)
		}
	}
	if st := probe(ctx, c, srv.URL+"/slow", 50*time.Millisecond); st.Up || st.Error == "" {
		t.Errorf("timeout: %+v", st)
	}
	if st := probe(ctx, c, "http://127.0.0.1:1/", time.Second); st.Up {
		t.Errorf("closed port: %+v", st)
	}
}

func object(name, url, every string, rev int64) sdk.Object {
	spec, _ := json.Marshal(Spec{URL: url, Every: every})
	return sdk.Object{Box: "notes", Name: name, Kind: Kind, Spec: spec, Revision: rev}
}

type reports struct {
	mu   sync.Mutex
	last map[string]Status
	revs map[string]int64
	n    map[string]int
}

func (r *reports) report(_ context.Context, name string, st Status, rev int64) error {
	r.mu.Lock()
	defer r.mu.Unlock()
	r.last[name], r.revs[name] = st, rev
	r.n[name]++
	return nil
}

func (r *reports) wait(t *testing.T, name string, ok func(Status, int64) bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for time.Now().Before(deadline) {
		r.mu.Lock()
		st, rev, seen := r.last[name], r.revs[name], r.n[name] > 0
		r.mu.Unlock()
		if seen && ok(st, rev) {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatalf("no matching report for %s", name)
}

func TestCheckerFollowsObjects(t *testing.T) {
	var mu sync.Mutex
	healthy := true
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		defer mu.Unlock()
		if !healthy {
			w.WriteHeader(http.StatusInternalServerError)
		}
	}))
	defer srv.Close()
	r := &reports{last: map[string]Status{}, revs: map[string]int64{}, n: map[string]int{}}
	ch := newChecker(r.report, slog.New(slog.NewTextHandler(io.Discard, nil)))
	defer ch.stop()
	ctx := context.Background()

	ch.sync(ctx, []sdk.Object{object("web", srv.URL, "1s", 3), object("bad", srv.URL, "fast", 3)})
	r.wait(t, "web", func(st Status, rev int64) bool { return st.Up && rev == 3 })
	r.wait(t, "bad", func(st Status, _ int64) bool { return strings.HasPrefix(st.Error, "invalid spec") })

	// The service fails: reported down, with the failure time kept.
	mu.Lock()
	healthy = false
	mu.Unlock()
	r.wait(t, "web", func(st Status, _ int64) bool { return !st.Up && !st.LastFailure.IsZero() })
	mu.Lock()
	healthy = true
	mu.Unlock()
	r.wait(t, "web", func(st Status, _ int64) bool { return st.Up && !st.LastFailure.IsZero() })

	// A new Box revision with the same spec keeps the check and reports the
	// new revision; a removed check stops.
	ch.sync(ctx, []sdk.Object{object("web", srv.URL, "1s", 4)})
	r.wait(t, "web", func(_ Status, rev int64) bool { return rev == 4 })
	ch.mu.Lock()
	n := len(ch.running)
	ch.mu.Unlock()
	if n != 1 {
		t.Errorf("%d checks running", n)
	}
}

func TestOperatorPage(t *testing.T) {
	s := &summary{}
	up, _ := json.Marshal(Status{Up: true, LatencyMS: 12, CheckedAt: time.Now()})
	down, _ := json.Marshal(Status{Error: "503 Service Unavailable", CheckedAt: time.Now()})
	a, b, c := object("web", "http://web:8080/healthz", "", 1), object("api", "http://api:9000/", "", 1), object("new", "http://x/", "", 1)
	a.Status = &sdk.ObjectStatus{Status: up}
	b.Box, b.Status = "wiki", &sdk.ObjectStatus{Status: down}
	s.set([]sdk.Object{b, c, a}, time.Now())
	srv := httptest.NewServer(s.handler())
	defer srv.Close()
	get := func(path string) string {
		resp, err := http.Get(srv.URL + path)
		if err != nil {
			t.Fatal(err)
		}
		defer resp.Body.Close()
		body, _ := io.ReadAll(resp.Body)
		return string(body)
	}
	metrics := get("/metrics")
	for _, want := range []string{`uptime_check_up{box="notes",check="web"} 1`, `uptime_check_up{box="wiki",check="api"} 0`, `uptime_check_latency_seconds{box="notes",check="web"} 0.012`} {
		if !strings.Contains(metrics, want) {
			t.Errorf("metrics lack %s:\n%s", want, metrics)
		}
	}
	if strings.Contains(metrics, `check="new"`) {
		t.Error("a check without status has metrics")
	}
	html := get("/")
	if !strings.Contains(html, "3 check(s)") || !strings.Contains(html, "waiting") || strings.Index(html, ">notes<") > strings.Index(html, ">wiki<") {
		t.Errorf("page:\n%s", html)
	}
}
