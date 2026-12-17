# internal/api

The master's HTTPS API (v1). Every route except enrollment requires a client certificate from the cluster CA; authorization uses the role in that certificate. The full route table is in the package comment in `api.go`.

## Key files

- `api.go` — router, auth, route table
- `boxes.go` — apply / get / delete Boxes
- `assign.go` — worker assignments
- `nodeops.go` — cordon, drain, etc.
- `logs.go, exec.go, exec_session.go` — logs and exec relayed to workers
- `secrets.go` — Secret endpoints
- `kinds.go` — plugin kinds
- `traefik.go` — Traefik HTTP provider
- `public.go` — unauthenticated endpoints

## Test

```sh
go test ./internal/api
```
