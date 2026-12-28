# internal/hoststat

Reads the CPU and memory use of the whole host from `/proc`, for the worker's status report. Use per instance comes from [`cgroupstat`](../cgroupstat).

## Key files

- `hoststat.go` — sampling and rate calculation

## Test

```sh
go test ./internal/hoststat
```
