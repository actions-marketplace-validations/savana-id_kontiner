# internal/preflight

Checks that a Linux host can run a worker: systemd, cgroup v2, runc, Btrfs tools, networking. Checks go through a `Prober` interface so they are testable.

## Key files

- `preflight.go` — checks
- `osprober.go` — real host prober
- `fstype_*.go` — filesystem type detection

## Test

```sh
go test ./internal/preflight
```
