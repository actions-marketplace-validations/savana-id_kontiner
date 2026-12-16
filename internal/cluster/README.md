# internal/cluster

Control-plane domain types shared by the scheduler and controller: nodes, resources, and generational assignments; plus node-name rules and a node registry.

## Key files

- `cluster.go` — core types
- `nodename.go` — node name validation
- `registry.go` — node registry

## Test

```sh
go test ./internal/cluster
```
