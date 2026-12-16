# internal/store

Control-plane key-value abstraction with compare-and-swap (etcd mod-revision semantics). Implementations: in-memory, file-backed, and etcd.

## Key files

- `store.go` — interface and MemKV
- `filekv.go` — file-backed KV
- `etcdkv.go` — etcd backend
- `snapshot.go` — snapshots

## Test

```sh
go test ./internal/store
```
