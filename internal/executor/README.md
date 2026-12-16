# internal/executor

Runs assigned instances as OCI containers with runc: pulls the image by digest, prepares a rootfs, binds volumes, writes a hardened bundle, runs the container, probes readiness inside its network namespace, and tears everything down on stop.

## Key files

- `executor.go` — instance lifecycle
- `material.go` — files/secrets prepared for an instance
- `secret_env.go` — secret env injection
- `user.go` — user/group resolution
- `netns_linux.go` — network namespace handling
- `*_smoke_test.go` — tests that need root + runc (skipped otherwise)
- `testdata/registryapp` — tiny registry image for the registry smoke test

## Test

```sh
go test ./internal/executor
```
