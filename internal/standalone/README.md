# internal/standalone

Runs workloads on a worker without a master: Box manifests in a directory are the desired state; the controller keeps replica counts, restarts with backoff, rolls changes stop-then-start, and stops removed workloads.

## Key files

- `standalone.go` — controller

## Test

```sh
go test ./internal/standalone
```
