# internal/monitoring

Builds the Box that `kt setup monitoring` installs: Loki, Prometheus and Grafana from public images, configured with read-only workload files, each with its own volume, with Kontiner dashboards provisioned.

## Key files

- `monitoring.go` — Box definition

## Test

```sh
go test ./internal/monitoring
```
