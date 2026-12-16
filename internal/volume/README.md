# internal/volume

Named persistent volumes on a worker, each a Btrfs subvolume with owner and generation metadata. Covers reservation, backup, Btrfs replication and moving volumes between nodes.

## Key files

- `volume.go` — volume model
- `reservation.go` — single-writer reservations
- `move.go, moveop.go` — moves between nodes
- `btrfsrepl.go` — Btrfs send/receive
- `backup.go` — backups
- `reconcile.go` — reconcile on startup

## Test

```sh
go test ./internal/volume
```
