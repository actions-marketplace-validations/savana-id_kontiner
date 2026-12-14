# Kontiner

Runtime container Linux dan orkestrator cluster kecil. Lihat [desain](DESIGN.md), [panduan operator](docs/README.md), dan [daftar tugas](tasks.md).

## Mulai pengembangan

Gunakan Go 1.26 atau versi kompatibel yang lebih baru.

```sh
go run ./cmd/kontiner --help
go test ./...
```

CLI awal menampilkan bantuan. Runtime dan perintah pengelolaan workload dilacak di daftar tugas.
