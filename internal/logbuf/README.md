# internal/logbuf

Per-instance local log buffer on the worker: size-capped rotating files so `kt logs` works even when Loki is unreachable.

## Key files

- `logbuf.go` — writer and rotation
- `cleanup.go` — removing old buffers

## Test

```sh
go test ./internal/logbuf
```
