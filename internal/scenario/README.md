# internal/scenario

Cross-package tests for the failure scenarios in [`DESIGN.md`](../../DESIGN.md): load balancing, worker loss and recovery, disk pressure, control-plane loss. They wire the real packages together without a host. The same scenarios are repeated on a lab using [`docs/testing.md`](../../docs/testing.md).

## Key files

- `scenario_test.go` — the scenarios

## Test

```sh
go test ./internal/scenario
```
