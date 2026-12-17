# internal/logrelay

Carries log and exec requests from the master API to workers and back. Workers only connect outward, so they long-poll for requests addressed to them. In-memory only.

## Key files

- `relay.go` — request queue and answers

## Test

```sh
go test ./internal/logrelay
```
