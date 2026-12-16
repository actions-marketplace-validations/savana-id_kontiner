# internal/dashboards

Defines Kontiner's built-in Grafana dashboards in Go and renders them as provisioning JSON. The Go code is the source of truth; the JSON in [`examples/observability/dashboards`](../../examples/observability/dashboards) is generated and checked by a golden test. Panels may only use metrics the exporter emits, well-known external metrics, or metrics listed in `Planned`.

## Key files

- `dashboards.go` — dashboard definitions
- `model.go` — Grafana JSON model

## Regenerate the JSON

```sh
go test ./internal/dashboards -update
```

## Test

```sh
go test ./internal/dashboards
```
