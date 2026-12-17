# internal/cron

Parses five-field cron expressions (with ranges, lists, steps, names and `@daily`-style shorthands) and computes the next activation. Used by CronJobs.

## Key files

- `cron.go` — parser and `Next`

## Test

```sh
go test ./internal/cron
```
