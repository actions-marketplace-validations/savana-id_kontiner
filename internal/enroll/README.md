# internal/enroll

Issues and redeems one-time worker enrollment tokens. Secrets are stored hashed; the store is safe across goroutines and processes (file lock) and writes atomically.

## Key files

- `enroll.go` — token store
- `lock_*.go, owner_*.go` — platform-specific locking and file ownership

## Test

```sh
go test ./internal/enroll
```
