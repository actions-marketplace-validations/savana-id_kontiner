# internal/master

The control plane: data-directory bootstrap (CA, enrollment tokens) and the controller loops — Box apply/delete, rollouts, autoscaling, CronJobs, node operations, networking, volumes, secrets and plugin kinds. The HTTP layer on top is [`api`](../api).

## Key files

- `master.go` — data dir and bootstrap
- `controller.go` — control loop entry point
- `boxes.go, boxdelete.go, boxstate.go` — Box lifecycle
- `rollout.go` — rollout reconcile
- `autoscale.go` — HPA wiring
- `cronjobs.go` — CronJobs
- `nodeops.go` — cordon/drain
- `network.go` — subnet and NodePort allocation
- `volumes.go, volumestate.go, restorehold.go` — volume placement and restore
- `kinds.go, plugins.go` — plugin kinds
- `servercert.go, selfsigned.go, revoke.go` — certificates

## Test

```sh
go test ./internal/master
```
