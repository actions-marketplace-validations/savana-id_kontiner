// Package metrics exposes Kontiner observations and scrape targets to Prometheus.
package metrics

import (
	"context"
	"encoding/json"
	"fmt"
	"math"
	"net"
	"net/http"
	"slices"
	"strconv"
	"strings"
)

type Sample struct {
	Labels map[string]string
	Value  float64
}

// Gauge is one metric family. Type is "gauge" (the default when empty) or
// "counter"; counters are monotonic totals whose names end in _total.
type Gauge struct {
	Name    string
	Help    string
	Type    string
	Samples []Sample
}

// Target is an operator-configured scrape address and its stable identity.
type Target struct {
	Address string
	Role    string
	Worker  string
}

type targetGroup struct {
	Targets []string          `json:"targets"`
	Labels  map[string]string `json:"labels"`
}

var labelEscaper = strings.NewReplacer("\\", "\\\\", "\n", "\\n", "\"", "\\\"")

// Handler exposes a read-only scrape handler. Collectors supply fixed metric
// and label names. If a snapshot fails, the scrape fails as a whole.
func Handler(collect func(context.Context) ([]Gauge, error)) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /metrics", func(w http.ResponseWriter, r *http.Request) {
		gauges, err := collect(r.Context())
		if err != nil {
			http.Error(w, "Kontiner metrics unavailable", http.StatusServiceUnavailable)
			return
		}
		w.Header().Set("Content-Type", "text/plain; version=0.0.4; charset=utf-8")
		for _, gauge := range gauges {
			typ := gauge.Type
			if typ == "" {
				typ = "gauge"
			}
			fmt.Fprintf(w, "# HELP %s %s\n# TYPE %s %s\n", gauge.Name, gauge.Help, gauge.Name, typ)
			for _, sample := range gauge.Samples {
				fmt.Fprint(w, gauge.Name)
				if len(sample.Labels) > 0 {
					keys := make([]string, 0, len(sample.Labels))
					for key := range sample.Labels {
						keys = append(keys, key)
					}
					slices.Sort(keys)
					fmt.Fprint(w, "{")
					for i, key := range keys {
						if i > 0 {
							fmt.Fprint(w, ",")
						}
						fmt.Fprintf(w, "%s=\"%s\"", key, labelEscaper.Replace(sample.Labels[key]))
					}
					fmt.Fprint(w, "}")
				}
				fmt.Fprintf(w, " %s\n", formatValue(sample.Value))
			}
		}
	})
	return mux
}

// formatValue prints whole numbers as plain integers (exact below 2^53) and
// other values in the shortest form that round-trips.
func formatValue(v float64) string {
	if v == math.Trunc(v) && math.Abs(v) < 1<<53 {
		return strconv.FormatFloat(v, 'f', -1, 64)
	}
	return strconv.FormatFloat(v, 'g', -1, 64)
}

// Discovery serves a complete list of operator-configured scrape targets.
func Discovery(targets []Target) (http.Handler, error) {
	groups := make([]targetGroup, 0, len(targets))
	seen := make(map[string]bool, len(targets))
	for i, target := range targets {
		host, port, err := net.SplitHostPort(target.Address)
		number, portErr := strconv.Atoi(port)
		if err != nil || portErr != nil || number < 1 || number > 65535 || host == "" ||
			strings.ContainsAny(host, "/@?# \t\r\n") || seen[target.Address] ||
			(target.Role != "master" && target.Role != "worker") || (target.Role == "worker" && target.Worker == "") {
			return nil, fmt.Errorf("invalid or duplicate metrics target at index %d", i)
		}
		seen[target.Address] = true
		labels := map[string]string{"role": target.Role}
		if target.Worker != "" {
			labels["worker"] = target.Worker
		}
		groups = append(groups, targetGroup{Targets: []string{target.Address}, Labels: labels})
	}
	mux := http.NewServeMux()
	mux.HandleFunc("GET /api/v1/metrics/targets", func(w http.ResponseWriter, _ *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		_ = json.NewEncoder(w).Encode(groups)
	})
	return mux, nil
}
