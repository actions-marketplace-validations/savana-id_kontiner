# Kontiner

Runtime container Linux dan orkestrator cluster kecil. Lihat [desain](DESIGN.md), [panduan operator](docs/README.md), dan [daftar tugas](tasks.md).

## Quick start

Cluster minimal: satu master dan satu worker Linux. Rilis biner belum dipublikasikan, jadi bangun dari source (Go 1.26+):

```sh
git clone https://github.com/savana-id/kontiner.git && cd kontiner
make build && sudo install bin/kt /usr/local/bin/
```

Untuk demo satu mesin (master dan worker di host yang sama, port 9443), cukup:

```sh
scripts/setup-demo.sh up        # juga: status, down, purge; atur dengan PORT=, WORKER_DIR=, dst. (lihat kepala skrip)
export KONTINER_CONFIG=~/kontiner-demo/config.json
bin/kt get nodes
```

Langkah manual untuk master dan worker terpisah:

### 1. Master

```sh
kt master init --data-dir /var/lib/kontiner
kt master serve --data-dir /var/lib/kontiner --listen :8443 \
  --advertise master.lab.example,10.0.0.5 &          # nama/IP yang dipakai worker; jalankan sebagai unit systemd di produksi
kt master user create alice --role operator --data-dir /var/lib/kontiner --out ~/.kontiner/alice
kt context add lab --server https://10.0.0.5:8443 --credentials ~/.kontiner/alice
kt node token create --ttl 1h --data-dir /var/lib/kontiner   # mencetak perintah join siap salin
```

### 2. Worker

Butuh systemd, cgroup v2, runc, dan direktori data di Btrfs.

```sh
sudo kt worker preflight
sudo kt node join --server https://10.0.0.5:8443 \
  --token <TOKEN> --ca-sha256 sha256:<FINGERPRINT> --name worker-a
sudo kt worker run
```

Di master, `kt get nodes` menampilkan `worker-a` dengan status `Ready` setelah heartbeat pertama.

### 3. Deploy

Image harus bisa ditarik worker dari registry HTTPS (lihat `kt registry init` di [setup worker](docs/setup-worker.md)).

```yaml
# hello.yaml
apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: { name: hello }
spec:
  members: [{ kind: Workload, name: hello }]
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata: { name: hello }
spec:
  image: registry.lab.example/hello:1.0
  replicas: 1
  resources:
    requests: { cpu: 100m, memory: 64Mi }
    limits: { cpu: 250m, memory: 128Mi, pids: 64 }
  readiness: { path: /ready, port: 8080 }
```

```sh
kt apply -f hello.yaml --dry-run     # validasi saja
kt apply -f hello.yaml --wait
kt describe box hello
```

Tanpa master, worker juga bisa menjalankan Box dari berkas lokal: salin `hello.yaml` ke `/var/lib/kontiner/boxes/` lalu `sudo kt worker run` ([mode standalone](docs/setup-worker.md#mode-standalone-tanpa-master)).

Selanjutnya: [setup master](docs/setup-master.md), [setup worker](docs/setup-worker.md), [deploy Box](docs/deploy-box.md), dan [status implementasi](tasks.md). State master saat ini disimpan di berkas; backend etcd belum tersedia.


Contoh manifest siap pakai ada di [`scripts/samples/`](scripts/samples): `web.yaml` (stateless, 2 replika, Service + Ingress) dan `redis.yaml` (stateful; volume `redis-data` dibuat otomatis saat apply).

### Melihat resource

`kt get KIND` menerima nama jamak, tunggal, atau singkatan:

| Kind | Juga diterima |
|---|---|
| `nodes` | `node`, `no` |
| `boxes` | `box`, `bx` |
| `workloads` | `workload`, `wl` |
| `services` | `service`, `svc` |
| `ingresses` | `ingress`, `ing` |
| `volumes` | `volume`, `vol` |
| `instances` | `instance`, `inst` |
| `operations` | `operation`, `op`, `ops` |

Contoh: `kt get box`, `kt get svc --output json`, `kt describe bx shop`, `kt delete bx shop`. Identitas deployer (CI) hanya melihat resource milik Box yang boleh ia pakai.

## Instal CLI

Untuk Linux amd64 dan arm64, tanpa Go dan tanpa login GitHub. Setelah rilis pertama dipublikasikan. Ganti `vX.Y.Z` dengan [rilis](https://github.com/savana-id/kontiner/releases) yang diinginkan:

```sh
curl -fsSL https://raw.githubusercontent.com/savana-id/kontiner/vX.Y.Z/install.sh | sh -s -- --version vX.Y.Z
kt version
```

- Binary dipasang ke `~/.local/bin` secara default. Ubah dengan `--bin-dir DIR`.
- Tanpa `--version`, rilis terbaru yang dipasang.
- Jalankan perintah yang sama dengan versi baru untuk upgrade.
- Installer memilih binary sesuai arsitektur, lalu memverifikasi SHA-256 terhadap `SHA256SUMS` rilis.
- `latest` di-resolve sekali menjadi satu tag. Binary dan `SHA256SUMS` selalu diambil dari tag itu.
- Unduhan hanya lewat HTTPS (TLS 1.2+, tanpa redirect ke HTTP), baik memakai curl maupun wget.
- Di CI, pin tag yang sama untuk `install.sh` dan `--version`.
- Installer juga memastikan binary bisa dijalankan dan versinya sesuai sebelum mengganti binary lama secara atomik. Bila ada kegagalan, binary lama tetap utuh.

Verifikasi manual tanpa installer:

```sh
curl -fsSLO https://github.com/savana-id/kontiner/releases/download/vX.Y.Z/kt-linux-amd64
curl -fsSLO https://github.com/savana-id/kontiner/releases/download/vX.Y.Z/SHA256SUMS
sha256sum -c SHA256SUMS --ignore-missing
gh attestation verify kt-linux-amd64 --repo savana-id/kontiner   # asal build (provenance)
```

Checksum hanya menjamin unduhan utuh. Asal artefak dibuktikan oleh attestasi build provenance GitHub, yang bisa diverifikasi dengan `gh attestation verify`.

Rilis dibuat otomatis saat tag `vX.Y.Z` di-push (`.github/workflows/release.yml`). Artefak dibangun dengan `scripts/dist.sh`, dan `scripts/test-install.sh` menguji installer secara offline.

## Deploy dari GitHub Actions

```yaml
- uses: savana-id/kontiner/actions/kontiner-deploy@v1
  with:
    kontiner-version: v0.1.0
    manifest: deploy/box.yaml
    server: ${{ secrets.KONTINER_SERVER }}
    ca-cert: ${{ secrets.KONTINER_CA_CERT }}
    client-cert: ${{ secrets.KONTINER_CLIENT_CERT }}
    client-key: ${{ secrets.KONTINER_CLIENT_KEY }}
```

| Action | `kontiner-version` yang kompatibel |
| --- | --- |
| `v1` | `v0.1.0` atau lebih baru dalam seri `v0.x`. Kontrak `apply --wait --output json` memakai kode keluar 0–5. |

- `kontiner-version` wajib dan eksplisit, agar deploy dapat direproduksi.
- Untuk versi action yang benar-benar tetap, pin ke SHA commit, misalnya `savana-id/kontiner/actions/kontiner-deploy@<sha40> # v1`.
- Panduan lengkap: [docs/deploy-box.md](docs/deploy-box.md#deploy-dari-ci).

## Mulai pengembangan

Gunakan Go 1.26 atau versi kompatibel yang lebih baru, serta GNU Make.

```sh
make help
make check
./bin/kt --help
```

Jalankan `make test` untuk tes Go, `make test-race` untuk race detector, dan
`make fmt` untuk format Go. Gunakan `make test PKG=./internal/image
TEST_FLAGS=-v` untuk menguji satu paket.

`make test-install` dan `make test-action` menjalankan uji integrasi lokal.
`make dist TAG=v0.1.0` membuat binary Linux amd64/arm64 dan `SHA256SUMS` di
`dist/v0.1.0/`. `make clean` menghapus binary lokal dari `bin/`.
