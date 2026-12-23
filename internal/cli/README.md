# internal/cli

Implements every `kt` command. [`cmd/kt`](../../cmd/kt) just calls `cli.Run`. Files are grouped by command area.

## Key files

- `cli.go` — command dispatch and help
- `client_cmds.go` — apply, get, delete, rollout… (operator commands talking to the API)
- `master_serve.go` — `kt master serve`
- `node_join.go, system_worker.go` — worker join / system worker
- `logs.go, exec.go` — `kt logs`, `kt exec`
- `monitoring.go, traefik.go` — `kt setup monitoring` / `kt setup traefik`
- `run.go` — `kt run` (a new Box from an image)
- `boxinit.go` — `kt box init` (templates in `boxtemplates/`)
- `systemd.go` — systemd unit install
- `output.go, describe.go` — table/JSON output

## Test

```sh
go test ./internal/cli
```
