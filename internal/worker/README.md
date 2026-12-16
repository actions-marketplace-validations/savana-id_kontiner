# internal/worker

The worker agent: host provisioning, data-directory layout, persistent identity, join, disk-pressure handling, metrics and the agent lifecycle (standalone or enrolled).

## Key files

- `agent.go` — agent lifecycle
- `config.go` — configuration
- `join.go` — joining a master
- `layout.go` — data-directory layout
- `state.go` — persistent identity/state
- `diskpressure.go` — disk pressure
- `metrics.go` — worker metrics

## Test

```sh
go test ./internal/worker
```
