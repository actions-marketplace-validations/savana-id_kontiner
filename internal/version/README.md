# internal/version

Build version and the master/worker compatibility rule: same major, worker at most one minor behind, never ahead. Upgrade master first, then workers one at a time.

## Key files

- `version.go` — version and compatibility check

## Test

```sh
go test ./internal/version
```
