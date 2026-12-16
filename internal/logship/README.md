# internal/logship

Ships buffered instance logs to Grafana Loki with the standard Kontiner labels, batching and retry. The local buffer stays the source of truth.

## Key files

- `logship.go` — push and retry
- `query.go` — Loki queries for `kt logs`
- `replay.go` — replay from the local buffer
- `identity_*.go` — platform-specific identity

## Test

```sh
go test ./internal/logship
```
