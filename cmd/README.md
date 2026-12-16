# cmd

Entry points for the binaries this repository builds. Each subfolder is a `main` package that stays tiny and delegates to `internal/`.

- [`kt/`](kt) — the `kt` CLI (master, worker, and operator commands).
- [`kontiner-deploy/`](kontiner-deploy) — the GitHub Action binary.

```sh
make build   # writes both binaries to bin/
```
