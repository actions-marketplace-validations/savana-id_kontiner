# cmd/kt

`main` for the `kt` binary. It hands everything to [`internal/cli`](../../internal/cli), except for one hidden helper subcommand used by [`internal/secretenv`](../../internal/secretenv) to inject secret environment variables into a container process.

Add new commands in `internal/cli`, not here.

```sh
go build -o bin/kt ./cmd/kt
```
