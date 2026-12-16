# internal/ca

Cluster PKI: a self-signed CA, created once at master bootstrap, that issues the API server certificate and client certificates (workers, operators, deployers) for mutual TLS.

## Key files

- `ca.go` — CA creation, issuing, roles
- `renew.go` — certificate renewal

## Test

```sh
go test ./internal/ca
```
