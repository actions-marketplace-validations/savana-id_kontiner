# internal/schema

Validates JSON against a small subset of JSON Schema, used for plugin kind specs. Schemas using unsupported keywords are rejected at compile time.

## Key files

- `schema.go` — compiler and validator

## Test

```sh
go test ./internal/schema
```
