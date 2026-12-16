# internal/traefik

Builds the Traefik ingress controller Box that `kt setup traefik` installs. Traefik reads routes from the master's HTTP provider over mTLS, so applying an Ingress needs no restart.

## Key files

- `traefik.go` — Box and config

## Test

```sh
go test ./internal/traefik
```
