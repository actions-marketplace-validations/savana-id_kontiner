# internal/secretenv

Injects secret environment variables into a container process without exposing values on argv, in the OCI bundle, or on disk. `kt` re-execs itself with a hidden subcommand (`secretenv.Command`) that reads values from an inherited pipe, merges them into the environment and `exec`s the application.

## Key files

- `env.go` — `Merge` and `Run`

## Test

```sh
go test ./internal/secretenv
```
