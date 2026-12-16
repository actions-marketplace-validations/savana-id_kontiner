# internal/podnet

Instance networking: one subnet per worker, a bridge plus veth per instance, routes (direct or IP-in-IP) between workers, Box isolation, NodePort proxying, and per-Box DNS.

## Key files

- `network.go` — bridge and veth setup
- `ipam.go` — address allocation
- `plan.go` — desired network plan
- `host.go` — host routes and firewall
- `nodeport.go` — NodePort proxy
- `dns.go` — Box DNS server

## Test

```sh
go test ./internal/podnet
```
