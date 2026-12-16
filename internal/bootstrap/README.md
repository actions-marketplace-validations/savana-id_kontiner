# internal/bootstrap

Builds a workload's native bootstrap configuration: the environment, secrets, and files injected when an instance starts. A reusable profile is the base; each workload layers overrides on top. (The cloud-init alternative is in [`nocloud`](../nocloud).)

## Key files

- `bootstrap.go` — profile + override merge

## Test

```sh
go test ./internal/bootstrap
```
