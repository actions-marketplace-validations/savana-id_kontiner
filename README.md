# Kontiner

Runtime container Linux dan orkestrator cluster kecil. Lihat [desain](DESIGN.md), [panduan operator](docs/README.md), dan [daftar tugas](tasks.md).

## Quick start

Tiga langkah: master, worker node, lalu CLI di mesin Anda sendiri. Semua
perintah memasang [rilis](https://github.com/savana-id/kontiner/releases)
terbaru untuk Linux amd64/arm64 dan memverifikasi checksum-nya.

### 1. Instal master

Siapkan Linux dengan systemd, cgroup v2, `runc`, tooling jaringan, dan
`btrfs-progs`, lalu jalankan di host master. Tidak ada opsi yang wajib:

```sh
curl -fsSL --proto '=https' --proto-redir '=https' https://github.com/savana-id/kontiner/releases/latest/download/install.sh | sudo sh -s -- master
```

Installer langsung menyiapkan semuanya sampai siap pakai:

- Alamat master default adalah IPv4 privat host (alamat sumber rute default,
  atau alamat privat pertama di luar bridge seperti docker0/kontiner0). Pakai
  `--address 10.0.0.5` untuk memilih IP lain, dan `--advertise kontiner.lab.example`
  untuk menambah nama DNS atau IP ke sertifikat API.
- Direktori data worker sistem (`/var/lib/kontiner-system-worker`) harus di
  Btrfs. Bila belum, installer otomatis membuat image Btrfs sparse 30G di
  `/var/lib/kontiner-system-worker.img`, mencatatnya di `/etc/fstab`, dan
  me-mount-nya. Ubah ukurannya dengan `--btrfs-image 50G`, matikan dengan
  `--no-btrfs-image`, atau pakai mount Btrfs sendiri dengan `--worker-data-dir DIR`.
- Master API berjalan di `https://ALAMAT:9433` lewat `kontiner-control-plane.target`,
  bersama `master-worker-node` untuk Box sistem (monitoring, Traefik, operator Vault).
- User admin dibuat, dan user yang menjalankan `sudo` mendapat context `master`,
  sehingga `kt get nodes` langsung jalan tanpa `sudo`.
- Di akhir, installer mencetak **perintah siap salin untuk memasang worker
  node** (sudah berisi token, fingerprint CA, dan versi master), serta perintah
  untuk memakai `kt` dari mesin lain.

Semua opsi tetap bisa ditentukan sendiri, misalnya:

```sh
curl -fsSL --proto '=https' --proto-redir '=https' https://github.com/savana-id/kontiner/releases/latest/download/install.sh | \
  sudo sh -s -- master --address 10.0.0.5 --advertise kontiner.lab.example --btrfs-image 50G
```

Image Btrfs cocok untuk lab dan host tunggal; untuk produksi, pakai disk Btrfs
sungguhan. Daftar lengkap opsi: [Panduan master](docs/setup-master.md#opsi)

### 2. Instal worker node

Di host worker, jalankan perintah yang dicetak master di langkah 1. Bentuknya:

```sh
curl -fsSL --proto '=https' --proto-redir '=https' https://github.com/savana-id/kontiner/releases/download/vX.Y.Z/install.sh | sudo env KONTINER_JOIN_TOKEN=TOKEN sh -s -- worker --server https://10.0.0.5:9433 --ca-sha256 sha256:CA_FINGERPRINT --version vX.Y.Z
```

- Token hanya berlaku sekali dan selama 1 jam. Untuk worker berikutnya, buat
  token baru di master:
  `sudo -u kontiner-master kt node token create --ttl 1h --data-dir /var/lib/kontiner-master`.
- Nama node default adalah hostname worker; ubah dengan `--name worker-a`.
- Installer dan versi worker dipin ke versi master, karena worker tidak boleh
  lebih baru dari master.
- Data worker ada di `/var/lib/kontiner`. Seperti master, bila belum di Btrfs
  installer membuat image Btrfs 30G otomatis; `--btrfs-image SIZE`,
  `--no-btrfs-image`, dan `--worker-data-dir DIR` juga berlaku di sini. Menjalankan ulang installer
  memakai identitas worker yang sudah tersimpan. [Panduan worker](docs/setup-worker.md#instal-worker-node)

Cek dari host master bahwa node sudah `Ready`:

```sh
kt get nodes
```

### 3. Instal CLI

Di host master, `kt` sudah terpasang dan siap pakai. Untuk mesin lain (laptop,
CI), buat kredensial di master, salin direktorinya ke mesin itu, lalu pasang CLI
sekaligus context-nya (tanpa `sudo`):

```sh
# di master
sudo kt master user create alice --role operator --data-dir /var/lib/kontiner-master --out ./alice && sudo chown -R "$USER" ./alice
# di mesin lain, setelah menyalin ./alice
curl -fsSL --proto '=https' --proto-redir '=https' https://github.com/savana-id/kontiner/releases/latest/download/install.sh | sh -s -- --server https://10.0.0.5:9433 --credentials ./alice
kt get nodes
```

Tanpa `--server`/`--credentials`, installer hanya memasang binary `kt` ke
`~/.local/bin`. Detail lain: [Instal binary CLI saja](#instal-binary-cli-saja).

### Kelola layanan

```sh
sudo systemctl restart kontiner-control-plane.target  # master dan worker sistem
sudo systemctl restart kontiner-worker.service        # dari host worker node
sudo journalctl -u kontiner-master -u kontiner-master-worker -n 50 --no-pager
```

Untuk mencopot, lihat [Uninstall](#uninstall). Untuk memasang langkah demi
langkah dari checkout repositori (build `kt`, Btrfs, unit systemd, join, dan
context), lihat [Instal dari source](docs/install-from-source.md).

### Demo satu host dari source

Demo membangun `kt` dengan Go 1.26+ dan GNU Make serta menjalankan master di
port 9443. Jalankan dari checkout repositori:

```sh
git clone https://github.com/savana-id/kontiner.git && cd kontiner
scripts/setup-demo.sh up            # juga: status, down, purge
REDIS=1 scripts/setup-demo.sh up    # opsional: deploy Redis dan tur CLI
POSTGRES=1 scripts/setup-demo.sh     # opsional: deploy dan uji PostgreSQL
export KONTINER_CONFIG=~/kontiner-demo/config.json
bin/kt get nodes
```

Demo baru yang hanya mengaktifkan monitoring atau Vault memakai
`master-worker-node`. Gunakan `SYSTEM_WORKER=1` untuk memilih mode itu secara
eksplisit. Demo Redis/PostgreSQL satu host memakai worker biasa. [Pilihan demo](docs/setup-master.md#demo-satu-host)

### Deploy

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

Gunakan context demo atau context operator untuk menjalankan perintah berikut.
Installer sudah menambahkan context `master` untuk user yang menjalankan `sudo`.
Sebagai root, awali perintah `kt` dengan
`sudo env KONTINER_CONFIG=/etc/kontiner/admin-context.json`.

```sh
kt apply -f hello.yaml --dry-run     # validasi saja
kt apply -f hello.yaml --wait
kt describe box hello
```

Ingin contoh aplikasi lengkap? `kt box init` menulis `box.yaml` berisi Gitea
(Git self-hosted dengan web UI) dan database PostgreSQL-nya, keduanya dari Docker Hub:

```sh
kt box init                          # atau: kt box init NAMA [-f FILE] [--host git.example.com]
kt secret set gitea credentials \
  --from-literal db_password=$(openssl rand -hex 24) \
  --from-literal secret_key=$(openssl rand -hex 32)
kt apply -f box.yaml --wait          # lalu buka http://WORKER_IP:30300/
```

Untuk membuka aplikasi lewat hostname dan HTTPS, pasang Traefik sekali, lalu
tambahkan Ingress ke Box. Satu Traefik di `master-worker-node` melayani semua
Ingress di port 80/443 ([Ingress dan TLS](docs/networking.md#ingress-publik-dan-tls)):

```sh
kt setup traefik
```

Tanpa master, worker juga bisa menjalankan Box dari berkas lokal: salin `hello.yaml` ke `/var/lib/kontiner/boxes/` lalu `sudo kt worker run` ([mode standalone](docs/setup-worker.md#mode-standalone-tanpa-master)).

Selanjutnya: [setup master](docs/setup-master.md), [setup worker](docs/setup-worker.md), [deploy Box](docs/deploy-box.md), dan [status implementasi](tasks.md). Master memakai etcd embedded secara default.


Contoh manifest siap pakai ada di [`scripts/samples/`](scripts/samples), termasuk `web.yaml` (stateless), `redis.yaml` (stateful), dan [PostgreSQL active/passive](scripts/samples/postgres-active-passive.md) dengan streaming replication dan failover manual.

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
| `external-secrets` | `external-secret`, `externalsecret`, `externalsecrets`, `es` |
| `secrets` | `secret` |

Contoh: `kt get box`, `kt get svc --output json`, `kt describe bx shop`, `kt delete bx shop`. Identitas deployer (CI) hanya melihat resource milik Box yang boleh ia pakai.

## Uninstall

Dari host master atau worker, jalankan `uninstall.sh`. Untuk worker yang
tergabung di cluster, jalankan `kt node drain NODE` dari master lebih dulu.

```sh
curl -fsSL --proto '=https' --proto-redir '=https' https://github.com/savana-id/kontiner/releases/latest/download/uninstall.sh | sudo sh -s --
```

Secara default, skrip ini menghentikan dan menonaktifkan service, menghapus
container yang tersisa, bridge `kontiner0` dan tabel nft `kontiner`, unit
systemd, serta `/usr/local/bin/kt`. Data dan `/etc/kontiner` tetap ada sehingga
installer bisa memasang ulang dengan CA, data etcd, identitas worker, dan volume
yang sama. Tambahkan `--purge` untuk juga menghapus direktori data (termasuk
semua volume), image Btrfs buatan installer beserta entri fstab-nya,
`/etc/kontiner`, user `kontiner-master`, serta context `master` dan
kredensialnya milik user yang menjalankan `sudo`. Skrip meminta konfirmasi; tanpa
terminal, pakai `--purge --yes`. Penghapusan ini tidak bisa dibatalkan.

## Instal binary CLI saja

Untuk Linux amd64 dan arm64, tanpa Go dan tanpa login GitHub. Memasang rilis terbaru:

```sh
curl -fsSL https://github.com/savana-id/kontiner/releases/latest/download/install.sh | sh
kt version
```

Versi tertentu (untuk skrip dan CI), dengan installer dari rilis yang sama:

```sh
curl -fsSL https://github.com/savana-id/kontiner/releases/download/v0.1.1/install.sh | sh -s -- --version v0.1.1
```

- Binary dipasang ke `~/.local/bin` secara default. Ubah dengan `--bin-dir DIR`.
- Tanpa `--version`, rilis terbaru yang dipasang.
- Jalankan perintah yang sama dengan versi baru untuk upgrade.
- Installer memilih binary sesuai arsitektur, lalu memverifikasi SHA-256 terhadap `SHA256SUMS` rilis.
- `latest` di-resolve sekali menjadi satu tag. Binary dan `SHA256SUMS` selalu diambil dari tag itu.
- Unduhan hanya lewat HTTPS (TLS 1.2+, tanpa redirect ke HTTP), baik memakai curl maupun wget.
- Di CI, pin tag yang sama untuk `install.sh` dan `--version`. Rilis sebelum `v0.1.1` belum memuat `install.sh` sebagai aset; untuk rilis itu ambil installer dari `https://raw.githubusercontent.com/savana-id/kontiner/TAG/install.sh`.
- Installer juga memastikan binary bisa dijalankan dan versinya sesuai sebelum mengganti binary lama secara atomik. Bila ada kegagalan, binary lama tetap utuh.

Verifikasi manual tanpa installer:

```sh
curl -fsSLO https://github.com/savana-id/kontiner/releases/latest/download/kt-linux-amd64
curl -fsSLO https://github.com/savana-id/kontiner/releases/latest/download/SHA256SUMS
sha256sum -c SHA256SUMS --ignore-missing
gh attestation verify kt-linux-amd64 --repo savana-id/kontiner   # asal build (provenance)
```

Checksum hanya menjamin unduhan utuh. Asal artefak dibuktikan oleh attestasi build provenance GitHub, yang bisa diverifikasi dengan `gh attestation verify`.

Setiap merge ke `main` yang mengubah kode menjadi rilis setelah CI lulus (`.github/workflows/auto-release.yml`): versi patch naik (`v0.1.0` → `v0.1.1`). Label pull request `release:minor` menaikkan versi minor, `release:skip` tidak membuat rilis, dan merge yang hanya mengubah dokumentasi (`docs/`, `*.md`) tidak dirilis. Tag `vX.Y.Z` yang di-push manual juga dirilis (`.github/workflows/release.yml`). Tag `v1` untuk action tetap dipindahkan secara sengaja (`promote-action.yml`). Artefak dibangun dengan `scripts/dist.sh`, dan `scripts/test-install.sh` menguji installer secara offline.

## Deploy dari GitHub Actions

Action **Kontiner Deploy** menjalankan `kt apply -f <manifest> --wait` dari
workflow GitHub: mengunduh `kt` dari rilis yang dipilih, memverifikasinya
dengan `SHA256SUMS`, apply manifest Box, menunggu rollout, lalu mengisi
output dan ringkasan job.

### 1. Yang perlu disiapkan

| Yang dibutuhkan | Dari mana |
| --- | --- |
| API Kontiner yang bisa dijangkau runner lewat HTTPS | Runner GitHub (`ubuntu-latest`) butuh alamat publik. Untuk API privat, pakai runner self-hosted di jaringan cluster. |
| Manifest Box di repo aplikasi, misalnya `deploy/box.yaml` | [docs/deploy-box.md](docs/deploy-box.md) |
| Image yang sudah di-push ke registry yang bisa diakses worker | Build dan push di job sebelumnya |
| Identitas deployer (sertifikat klien) | Diterbitkan di host master, lihat langkah 2 |

### 2. Terbitkan identitas deployer

Jalankan di host master. Ganti `hello` dengan nama Box.

```sh
sudo /usr/local/bin/kt master user create github-ci-hello \
  --role deployer --box hello --valid-for 720h \
  --data-dir /var/lib/kontiner-master --out ci/
```

Perintah ini menulis `ci/ca.crt`, `ci/client.crt`, dan `ci/client.key`.
`--box` membatasi identitas ke Box itu saja. Peran deployer bisa apply,
rollback, mengubah workload (scale/env), melihat Box, serta melihat dan
membatalkan operasinya sendiri; tidak bisa mengelola node, secret, atau
identitas.

### 3. Simpan sebagai secret GitHub

Di repo aplikasi: **Settings → Environments → New environment** (misalnya
`production`), lalu tambahkan empat secret ini:

| Secret | Isi |
| --- | --- |
| `KONTINER_SERVER` | URL API, misalnya `https://kontiner.example.com:9433` atau `https://203.0.113.10:9443` |
| `KONTINER_CA_CERT` | isi `ci/ca.crt` |
| `KONTINER_CLIENT_CERT` | isi `ci/client.crt` |
| `KONTINER_CLIENT_KEY` | isi `ci/client.key` |

Atau dengan `gh` CLI:

```sh
gh secret set KONTINER_SERVER --env production --body https://kontiner.example.com:9433
gh secret set KONTINER_CA_CERT --env production < ci/ca.crt
gh secret set KONTINER_CLIENT_CERT --env production < ci/client.crt
gh secret set KONTINER_CLIENT_KEY --env production < ci/client.key
rm -rf ci/   # jangan simpan kunci di disk lebih lama dari perlu
```

Host di `KONTINER_SERVER` harus tercantum di sertifikat server API: nama atau
IP dari `--advertise` master. Sertifikat deployer kedaluwarsa sesuai
`--valid-for`. Terbitkan ulang lalu perbarui `KONTINER_CLIENT_CERT` dan
`KONTINER_CLIENT_KEY` sebelum tanggal itu.

### 4. Workflow

Simpan sebagai `.github/workflows/deploy.yml` di repo aplikasi
(juga ada di [examples/github-actions/deploy.yml](examples/github-actions/deploy.yml)):

```yaml
name: Deploy
on:
  push:
    branches: [main]
permissions:
  contents: read
concurrency:            # satu deploy per Box; push berikutnya menunggu
  group: deploy-hello
  cancel-in-progress: false
jobs:
  deploy:
    runs-on: ubuntu-latest
    environment: production
    steps:
      - uses: actions/checkout@v5
      - id: deploy
        uses: savana-id/kontiner@v0.1.2
        with:
          kontiner-version: v0.1.2
          manifest: deploy/box.yaml
          server: ${{ secrets.KONTINER_SERVER }}
          ca-cert: ${{ secrets.KONTINER_CA_CERT }}
          client-cert: ${{ secrets.KONTINER_CLIENT_CERT }}
          client-key: ${{ secrets.KONTINER_CLIENT_KEY }}
          timeout: 10m
      - if: always()
        run: echo "Box ${{ steps.deploy.outputs.box }}: ${{ steps.deploy.outputs.status }} (${{ steps.deploy.outputs.operation-id }})"
```

`savana-id/kontiner@v0.1.2` adalah action di root repo, sama seperti di
Marketplace; rilis sebelum `v0.1.2` hanya punya path
`savana-id/kontiner/actions/kontiner-deploy@<tag>`. Tag `@v1` baru bisa
dipakai setelah dipromosikan (`promote-action.yml`). Untuk versi action yang
benar-benar tetap, pin ke SHA commit: `savana-id/kontiner@<sha40> # v0.1.2`.

### Input

| Input | Wajib | Default | Keterangan |
| --- | --- | --- | --- |
| `manifest` | ya | | Path manifest Box, relatif ke workspace |
| `kontiner-version` | ya | | Rilis `kt` yang dijalankan, misalnya `v0.1.2`. `latest` ditolak agar deploy bisa direproduksi. Harus kompatibel dengan versi master. |
| `server` | ya, kecuali pakai `context` | | URL `https://` API Kontiner |
| `ca-cert` | bersama `server` | | PEM CA cluster |
| `client-cert` | bersama `server` | | PEM sertifikat deployer |
| `client-key` | bersama `server` | | PEM kunci deployer |
| `context` | tidak | | Nama context `kt` yang sudah dikonfigurasi di runner self-hosted, pengganti empat input koneksi |
| `timeout` | tidak | `15m` | Lama menunggu rollout. Timeout tidak membatalkan operasi. |
| `download-url` | tidak | rilis GitHub | Mirror `https://` aset rilis; tetap diverifikasi dengan `SHA256SUMS` |

### Output

| Output | Isi |
| --- | --- |
| `operation-id` | ID operasi apply (juga terisi saat timeout) |
| `box` | Nama Box |
| `status` | `Succeeded`, `Failed`, `Aborted`, `Running` (timeout), atau `Error` |
| `timed-out` | `"true"` bila waktu tunggu habis dan operasi masih berjalan |

Step gagal bila status bukan `Succeeded`. Saat timeout, lanjutkan dengan
`kt operation wait <operation-id>`. Error "operasi lain sedang berjalan"
berarti deploy lain untuk Box yang sama belum selesai; `concurrency` di atas
mencegahnya. Panduan lengkap, kontrak kode keluar, dan cara kerja action ada
di [docs/deploy-box.md](docs/deploy-box.md#deploy-dari-ci).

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
