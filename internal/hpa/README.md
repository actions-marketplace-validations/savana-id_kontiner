# internal/hpa

Horizontal autoscaling: decides replica counts from CPU usage relative to CPU request (`desired = ceil(current * utilization / target)`, clamped). Scale-up is immediate but conservative; scale-down waits for complete samples, a stabilization window and a cooldown.

## Key files

- `hpa.go` — decision logic

## Test

```sh
go test ./internal/hpa
```
