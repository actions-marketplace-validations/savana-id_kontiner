// Package dashboards defines Kontiner's built-in Grafana dashboards and renders
// them as provisioning JSON. The Go definitions are the single source of truth:
// the JSON files shipped in the Grafana image are generated from them and a
// golden test keeps the two in sync (regenerate with
// `go test ./internal/dashboards -update`).
//
// Panels may only reference metrics the exporter actually emits, well-known
// external metrics (etcd, Prometheus `up`), or metrics declared in Planned with
// the ticket that will provide them. Panels that depend on a planned metric are
// annotated automatically, so an operator can see which elements have no data
// yet and why.
package dashboards

import (
	"encoding/json"
	"fmt"
	"regexp"
	"sort"
	"strings"
)

// Datasource UIDs provisioned by examples/observability/datasources.yml.
const (
	PrometheusUID = "kontiner-prometheus"
	LokiUID       = "kontiner-loki"
)

// Datasource kinds.
const (
	Prometheus = "prometheus"
	Loki       = "loki"
)

// Dashboard is one built-in dashboard.
type Dashboard struct {
	UID         string
	Title       string
	Tags        []string
	Vars        []Var
	Panels      []Panel
	Annotations []Annotation
}

// Annotation marks events on every time series panel of the dashboard: a
// Prometheus expression that is non-empty at the event, or a Loki query
// whose lines are the events.
type Annotation struct {
	Name  string
	DS    string // Prometheus or Loki
	Expr  string
	Title string // Prometheus: title format, e.g. "{{box}}"
	Color string
}

// Var is a templating variable backed by a label_values query.
type Var struct {
	Name  string
	Label string
	DS    string // Prometheus or Loki
	Query string
}

// Panel is one visualization.
type Panel struct {
	Title       string
	Description string
	Type        string // timeseries, stat, logs, table
	DS          string // Prometheus or Loki
	Unit        string
	W, H        int
	Targets     []Target
	// Columns, for a table: each query's value column ("Value #A" for the
	// first query) gets this header and unit; every column not listed here
	// or in Labels is hidden. Labels are the label columns to show, in order.
	Columns []Column
	Labels  []Column
}

// Column is one column of a table panel.
type Column struct {
	Field string // "Value #A", or a label name
	Title string
	Unit  string
}

// Target is one query of a panel.
type Target struct {
	Expr   string
	Legend string
}

var quoted = regexp.MustCompile(`"(?:[^"\\]|\\.)*"`)
var ident = regexp.MustCompile(`[A-Za-z_:][A-Za-z0-9_:]*`)

// sortedFields returns the field names of order, by position.
func sortedFields(order map[string]int) []string {
	out := make([]string, len(order))
	for name, i := range order {
		out[i] = name
	}
	return out
}

// MetricsIn returns the Kontiner and etcd metric names (plus `up`) referenced
// by a PromQL expression. Quoted label values are ignored.
func MetricsIn(expr string) []string {
	stripped := quoted.ReplaceAllString(expr, `""`)
	seen := map[string]bool{}
	var out []string
	for _, tok := range ident.FindAllString(stripped, -1) {
		if strings.HasPrefix(tok, "kontiner_") || strings.HasPrefix(tok, "etcd_") || tok == "up" {
			if !seen[tok] {
				seen[tok] = true
				out = append(out, tok)
			}
		}
	}
	sort.Strings(out)
	return out
}

// pendingMetrics lists the planned metrics a panel depends on.
func (p Panel) pendingMetrics() []string {
	if p.DS != Prometheus {
		return nil
	}
	var out []string
	seen := map[string]bool{}
	for _, t := range p.Targets {
		for _, m := range MetricsIn(t.Expr) {
			if _, ok := Planned[m]; ok && !seen[m] {
				seen[m] = true
				out = append(out, m)
			}
		}
	}
	sort.Strings(out)
	return out
}

func (p Panel) description() string {
	pending := p.pendingMetrics()
	if len(pending) == 0 {
		return p.Description
	}
	parts := make([]string, len(pending))
	for i, m := range pending {
		parts[i] = fmt.Sprintf("`%s` (%s)", m, Planned[m])
	}
	note := "Belum ada data: menunggu metrik " + strings.Join(parts, ", ") + "."
	if p.Description == "" {
		return note
	}
	return p.Description + "\n\n" + note
}

func dsRef(kind string) map[string]string {
	if kind == Loki {
		return map[string]string{"type": Loki, "uid": LokiUID}
	}
	return map[string]string{"type": Prometheus, "uid": PrometheusUID}
}

// Render returns the provisioning JSON for d. Panels flow left to right in
// Grafana's 24-column grid.
func Render(d Dashboard) ([]byte, error) {
	type gridPos struct {
		H int `json:"h"`
		W int `json:"w"`
		X int `json:"x"`
		Y int `json:"y"`
	}
	type target struct {
		RefID        string            `json:"refId"`
		Datasource   map[string]string `json:"datasource"`
		Expr         string            `json:"expr"`
		LegendFormat string            `json:"legendFormat,omitempty"`
		Format       string            `json:"format,omitempty"`
		Instant      bool              `json:"instant,omitempty"`
		Range        *bool             `json:"range,omitempty"`
	}
	type panel struct {
		ID              int               `json:"id"`
		Type            string            `json:"type"`
		Title           string            `json:"title"`
		Description     string            `json:"description,omitempty"`
		Datasource      map[string]string `json:"datasource"`
		GridPos         gridPos           `json:"gridPos"`
		FieldConfig     map[string]any    `json:"fieldConfig"`
		Options         map[string]any    `json:"options"`
		Targets         []target          `json:"targets"`
		Transformations []any             `json:"transformations,omitempty"`
	}
	type variable struct {
		Name       string            `json:"name"`
		Label      string            `json:"label"`
		Type       string            `json:"type"`
		Datasource map[string]string `json:"datasource"`
		Query      string            `json:"query"`
		Definition string            `json:"definition"`
		Refresh    int               `json:"refresh"`
		IncludeAll bool              `json:"includeAll"`
		Multi      bool              `json:"multi"`
		AllValue   string            `json:"allValue"`
		Current    map[string]any    `json:"current"`
	}

	var panels []panel
	x, y, rowH := 0, 0, 0
	for i, p := range d.Panels {
		w, h := p.W, p.H
		if w <= 0 || w > 24 {
			return nil, fmt.Errorf("dashboard %s panel %q: width %d out of range", d.UID, p.Title, w)
		}
		if h <= 0 {
			return nil, fmt.Errorf("dashboard %s panel %q: height %d", d.UID, p.Title, h)
		}
		if x+w > 24 {
			x, y, rowH = 0, y+rowH, 0
		}
		var targets []target
		table := p.Type == "table"
		for j, t := range p.Targets {
			tg := target{RefID: string(rune('A' + j)), Datasource: dsRef(p.DS), Expr: t.Expr, LegendFormat: t.Legend}
			if table {
				no := false
				tg.Format, tg.Instant, tg.Range = "table", true, &no
			}
			targets = append(targets, tg)
		}
		defaults := map[string]any{}
		if p.Unit != "" {
			defaults["unit"] = p.Unit
		}
		options := map[string]any{}
		overrides := []any{}
		var transforms []any
		switch p.Type {
		case "logs":
			options = map[string]any{"showTime": true, "wrapLogMessage": true, "sortOrder": "Descending"}
		case "table":
			options = map[string]any{"showHeader": true, "cellHeight": "sm"}
			names, order := map[string]string{}, map[string]int{}
			for n, c := range append(append([]Column(nil), p.Labels...), p.Columns...) {
				names[c.Field], order[c.Field] = c.Title, n
				if c.Unit != "" {
					overrides = append(overrides, map[string]any{
						"matcher":    map[string]string{"id": "byName", "options": c.Field},
						"properties": []any{map[string]any{"id": "unit", "value": c.Unit}}})
				}
			}
			// One row per label set: the queries' value columns side by
			// side; columns not listed are hidden.
			transforms = []any{
				map[string]any{"id": "merge", "options": map[string]any{}},
				map[string]any{"id": "filterFieldsByName", "options": map[string]any{
					"include": map[string]any{"names": sortedFields(order)}}},
				map[string]any{"id": "organize", "options": map[string]any{
					"indexByName": order, "renameByName": names}},
			}
		}
		panels = append(panels, panel{
			ID: i + 1, Type: p.Type, Title: p.Title, Description: p.description(), Datasource: dsRef(p.DS),
			GridPos:     gridPos{H: h, W: w, X: x, Y: y},
			FieldConfig: map[string]any{"defaults": defaults, "overrides": overrides},
			Options:     options, Targets: targets, Transformations: transforms,
		})
		x += w
		if h > rowH {
			rowH = h
		}
	}

	vars := []variable{}
	for _, v := range d.Vars {
		vars = append(vars, variable{
			Name: v.Name, Label: v.Label, Type: "query", Datasource: dsRef(v.DS), Query: v.Query,
			Definition: v.Query, Refresh: 2, IncludeAll: true, Multi: true, AllValue: ".+",
			Current: map[string]any{"text": "All", "value": "$__all"},
		})
	}

	annotations := []any{map[string]any{
		"builtIn": 1, "name": "Annotations & Alerts", "type": "dashboard", "enable": true, "hide": true,
		"iconColor":  "rgba(0, 211, 255, 1)",
		"datasource": map[string]string{"type": "grafana", "uid": "-- Grafana --"},
	}}
	for _, a := range d.Annotations {
		ann := map[string]any{"name": a.Name, "datasource": dsRef(a.DS), "enable": true, "iconColor": a.Color, "expr": a.Expr}
		if a.DS == Prometheus {
			ann["step"], ann["titleFormat"], ann["useValueForTime"] = "60s", a.Title, false
		}
		annotations = append(annotations, ann)
	}

	out := map[string]any{
		"annotations":   map[string]any{"list": annotations},
		"uid":           d.UID,
		"title":         d.Title,
		"tags":          d.Tags,
		"schemaVersion": 39,
		"version":       1,
		"editable":      false,
		"timezone":      "browser",
		"refresh":       "30s",
		"time":          map[string]string{"from": "now-6h", "to": "now"},
		"templating":    map[string]any{"list": vars},
		"panels":        panels,
	}
	b, err := json.MarshalIndent(out, "", "  ")
	if err != nil {
		return nil, err
	}
	return append(b, '\n'), nil
}
