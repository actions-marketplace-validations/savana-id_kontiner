# internal/nocloud

Builds an optional NoCloud cloud-init seed for system images that support cloud-init. Refuses to write any seed that contains a secret value.

## Key files

- `nocloud.go` — seed rendering

## Test

```sh
go test ./internal/nocloud
```
