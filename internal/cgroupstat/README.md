# internal/cgroupstat

Reads cgroup v2 accounting for an instance and turns cumulative CPU counters into usage over time. Feeds [`hpa`](../hpa) (CPU vs request) and [`vertical`](../vertical) (memory peak, throttling, OOM kills).

## Key files

- `cgroupstat.go` — sampling and rate calculation

## Test

```sh
go test ./internal/cgroupstat
```
