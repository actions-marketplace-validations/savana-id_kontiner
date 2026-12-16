# internal/instance

Worker-side instance status, events, readiness probing and cleanup after failure. Pure logic; runc and network calls sit behind interfaces.

## Key files

- `status.go` — status model
- `event.go` — events
- `probe.go` — readiness probes
- `cleanup.go` — teardown after failure

## Test

```sh
go test ./internal/instance
```
