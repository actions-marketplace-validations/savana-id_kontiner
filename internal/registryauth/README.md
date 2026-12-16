# internal/registryauth

Authorizing HTTPS front for Kontiner's private registry. The registry listens on loopback; this proxy enforces roles (`push` for CI, `pull` for workers). Secrets are stored as SHA-256 hashes.

## Key files

- `registryauth.go` — credentials and roles
- `front.go` — proxy

## Test

```sh
go test ./internal/registryauth
```
