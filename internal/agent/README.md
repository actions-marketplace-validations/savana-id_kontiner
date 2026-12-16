# internal/agent

Connects a worker to its master: enrollment (join), the mTLS client for the node API, and the sync loop that runs assignments through an executor and reports instance status. Also carries log shipping, exec, ingress and volume moves on the worker side.

## Key files

- `connect.go` — enrollment and mTLS client
- `sync.go` — assignment sync loop
- `session.go` — agent session lifecycle
- `logs.go, logship.go` — serve and ship logs
- `exec.go` — run `kt exec` requests
- `volumes.go, moves.go` — volume reporting and moves
- `ingress.go` — ingress agent role

## Test

```sh
go test ./internal/agent
```
