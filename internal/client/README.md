# internal/client

Talks to the master API over mTLS for the operator CLI and CI. Connection settings come from flags or a named context in `~/.kontiner/config.json` that points at a credentials directory (`ca.crt`, `client.crt`, `client.key`).

## Key files

- `client.go` — config loading and HTTP client

## Test

```sh
go test ./internal/client
```
