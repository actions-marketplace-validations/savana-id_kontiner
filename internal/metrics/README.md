# internal/metrics

Exposes Kontiner metrics and scrape targets to Prometheus. Any metric added here must also appear on a dashboard (enforced by [`dashboards`](../dashboards) tests).

## Key files

- `metrics.go` — exporter

## Test

```sh
go test ./internal/metrics
```
