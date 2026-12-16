# boxtemplates

Starter Box manifests embedded into `kt` (via `go:embed` in [`../boxinit.go`](../boxinit.go)) and written out by `kt box init`.

- `gitea-postgres.yaml.tmpl` — Gitea backed by PostgreSQL.

Templates use Go `text/template` (`{{.Name}}` is the Box name). A new template needs its own `go:embed` line and wiring in `boxinit.go`.
