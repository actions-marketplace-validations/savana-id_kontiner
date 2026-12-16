# internal/scheduler

Places workload replicas onto nodes using resource requests, architecture, labels, cordon/drain, free disk and volume locality, spreading stateless replicas. Reports why each rejected node was rejected.

## Key files

- `scheduler.go` — placement

## Test

```sh
go test ./internal/scheduler
```
