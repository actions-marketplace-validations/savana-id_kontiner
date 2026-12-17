# internal/operation

Asynchronous control-plane operations (apply, move, …): idempotent by key, at most one in flight per target, with timestamped phase progress persisted in the KV store.

## Key files

- `operation.go` — operation model and transitions

## Test

```sh
go test ./internal/operation
```
