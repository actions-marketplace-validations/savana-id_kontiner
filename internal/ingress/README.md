# internal/ingress

Models HTTP(S) ingress rules (host + path → Service), TLS material, and a safe-update flow: a candidate config is validated before going live and the previous config is kept on failure.

## Key files

- `ingress.go` — rules and validation
- `manager.go` — safe update

## Test

```sh
go test ./internal/ingress
```
