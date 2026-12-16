# internal/service

Services: a stable private name and the ready endpoints behind it. Only ready instances of the current placement generation get traffic.

## Key files

- `service.go` — endpoint selection

## Test

```sh
go test ./internal/service
```
