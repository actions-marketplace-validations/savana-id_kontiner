package main

import (
	"context"
	"encoding/json"
	"fmt"
	"html/template"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/savana-id/kontiner/sdk"
)

// Row is one check as the operator shows it.
type Row struct {
	Box, Name, URL string
	Reported       bool
	Status         Status
}

// summary holds the latest view of every check in every Box.
type summary struct {
	mu   sync.RWMutex
	rows []Row
	at   time.Time
}

func (s *summary) set(items []sdk.Object, now time.Time) {
	rows := make([]Row, 0, len(items))
	for _, o := range items {
		var spec Spec
		_ = o.DecodeSpec(&spec)
		r := Row{Box: o.Box, Name: o.Name, URL: spec.URL}
		// A status about an older revision of the check is still shown:
		// the agent reports the new one at its next probe.
		if o.Status != nil && json.Unmarshal(o.Status.Status, &r.Status) == nil {
			r.Reported = true
		}
		rows = append(rows, r)
	}
	sort.Slice(rows, func(i, j int) bool {
		if rows[i].Box != rows[j].Box {
			return rows[i].Box < rows[j].Box
		}
		return rows[i].Name < rows[j].Name
	})
	s.mu.Lock()
	s.rows, s.at = rows, now
	s.mu.Unlock()
}

func (s *summary) get() ([]Row, time.Time) {
	s.mu.RLock()
	defer s.mu.RUnlock()
	return s.rows, s.at
}

var page = template.Must(template.New("page").Parse(`<!DOCTYPE html>
<html><head><meta charset="utf-8"><title>Uptime</title>
<style>body{font:14px system-ui,sans-serif;margin:2rem}table{border-collapse:collapse}td,th{padding:.3rem .8rem;text-align:left;border-bottom:1px solid #ddd}.up{color:#13795b}.down{color:#b42318}.none{color:#777}</style>
</head><body><h1>Uptime</h1><p>{{len .Rows}} check(s), read {{.At.Format "2006-01-02 15:04:05 UTC"}}</p>
<table><tr><th>Box</th><th>Check</th><th>URL</th><th>State</th><th>Latency</th><th>Checked</th><th>Last failure</th></tr>
{{range .Rows}}<tr><td>{{.Box}}</td><td>{{.Name}}</td><td>{{.URL}}</td>
{{if not .Reported}}<td class="none">waiting</td><td></td><td></td><td></td>
{{else}}<td class="{{if .Status.Up}}up">up{{else}}down" title="{{.Status.Error}}">down{{end}}</td><td>{{.Status.LatencyMS}} ms</td><td>{{.Status.CheckedAt.Format "15:04:05"}}</td><td>{{if not .Status.LastFailure.IsZero}}{{.Status.LastFailure.Format "2006-01-02 15:04"}}{{end}}</td>{{end}}</tr>
{{end}}</table></body></html>`))

func label(v string) string { return strconv.Quote(v) }

func (s *summary) handler() http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /{$}", func(w http.ResponseWriter, r *http.Request) {
		rows, at := s.get()
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		_ = page.Execute(w, struct {
			Rows []Row
			At   time.Time
		}{rows, at})
	})
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		rows, _ := s.get()
		var b strings.Builder
		b.WriteString("# HELP uptime_check_up Whether the check's last probe succeeded (1) or failed (0).\n# TYPE uptime_check_up gauge\n")
		for _, row := range rows {
			if row.Reported {
				up := 0
				if row.Status.Up {
					up = 1
				}
				fmt.Fprintf(&b, "uptime_check_up{box=%s,check=%s} %d\n", label(row.Box), label(row.Name), up)
			}
		}
		b.WriteString("# HELP uptime_check_latency_seconds The duration of the check's last probe.\n# TYPE uptime_check_latency_seconds gauge\n")
		for _, row := range rows {
			if row.Reported {
				fmt.Fprintf(&b, "uptime_check_latency_seconds{box=%s,check=%s} %g\n", label(row.Box), label(row.Name), float64(row.Status.LatencyMS)/1000)
			}
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4")
		_, _ = w.Write([]byte(b.String()))
	})
	return mux
}

// runOperator reads every UptimeCheck in every Box with its status every
// 15 seconds. Statuses do not change the kind's watch version, so a summary
// of them polls rather than watches.
func runOperator(ctx context.Context, c *sdk.Client, addr string, log *slog.Logger) error {
	s := &summary{}
	srv := &http.Server{Addr: addr, Handler: s.handler(), ReadHeaderTimeout: 5 * time.Second}
	go func() {
		<-ctx.Done()
		sctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = srv.Shutdown(sctx)
	}()
	go func() {
		t := time.NewTicker(15 * time.Second)
		defer t.Stop()
		for {
			l, err := c.ListObjects(ctx, Kind, "")
			if err != nil {
				log.Warn("list checks", "err", err)
			} else {
				s.set(l.Items, time.Now().UTC())
			}
			select {
			case <-ctx.Done():
				return
			case <-t.C:
			}
		}
	}()
	log.Info("operator started", "addr", addr)
	if err := srv.ListenAndServe(); err != http.ErrServerClosed {
		return err
	}
	return nil
}
