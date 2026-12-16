# internal/runtime

Builds OCI runtime specs with Kontiner's secure defaults (incl. seccomp) and drives runc. Spec building is pure and tested; running containers needs root.

## Key files

- `spec.go, ocispec.go` — spec building
- `seccomp.go` — seccomp profile
- `runc.go` — runc commands

## Test

```sh
go test ./internal/runtime
```
