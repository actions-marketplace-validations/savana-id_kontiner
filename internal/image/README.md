# internal/image

OCI image references and a content-addressed local cache of image rootfs keyed by digest. Handles pulling from registries, importing, platform selection, extraction and pruning.

## Key files

- `reference.go` — image reference parsing
- `puller.go, registry.go` — pulling from registries
- `credentials.go` — pull credentials: node file (Kontiner or Docker config format), per-pull credentials from imagePullSecrets, Docker Hub host aliases
- `cache.go` — digest-keyed cache
- `extract.go, rootfs.go` — layer extraction and rootfs
- `import.go` — import local archives
- `prune.go` — cache cleanup

## Test

```sh
go test ./internal/image
```
