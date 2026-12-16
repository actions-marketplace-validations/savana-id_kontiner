# internal/dns

Builds the private DNS zone that points Service names at the cluster's private ingress address.

## Key files

- `dns.go` — zone building

## Test

```sh
go test ./internal/dns
```
