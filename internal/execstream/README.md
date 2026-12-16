# internal/execstream

Wire format for interactive `kt exec -i/-t` sessions. Frames are `1-byte type | 4-byte big-endian length | payload`; the master relays frames between CLI and worker.

## Key files

- `stream.go` — frame types, reader and writer

## Test

```sh
go test ./internal/execstream
```
