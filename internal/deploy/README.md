# internal/deploy

The machine-readable contract of `kt apply -f FILE --wait --output json` (result JSON and exit codes), consumed by CI integrations such as the GitHub Action. Changing it is a breaking change for CI users.

## Key files

- `result.go` — `Result` type and exit codes

## Test

```sh
go test ./internal/deploy
```
