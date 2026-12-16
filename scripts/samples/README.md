# Sample Box manifests

Example manifests you can `kt apply -f`. All `*.yaml` files here are parsed and validated by `go test ./internal/manifest`, so keep them valid.

| File | Shows |
|---|---|
| `web.yaml` | A stateless web workload. |
| `redis.yaml` | A stateful workload with a volume and a NodePort Service. |
| `postgres-active-passive.yaml` | PostgreSQL streaming replication; walkthrough in [`postgres-active-passive.md`](postgres-active-passive.md). |
| `vault-demo.yaml` | Secrets from Vault via the Vault plugin. |
| `network-box1.yaml`, `network-box2.yaml` | Network isolation between Boxes. |
| `network-vms-cross1.yaml`, `network-vms-cross2.yaml` | Instances spread across workers on different networks. |

```sh
kt apply -f scripts/samples/redis.yaml --wait
```
