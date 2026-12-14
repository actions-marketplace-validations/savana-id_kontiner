# Setup master

**Status** — `kontiner master init`, `master serve`, `master user create`, dan `node token create` sudah tersedia (✅). Perintah lain masih rancangan. State master disimpan di satu file (`master/state.json`) sampai etcd menggantikannya.

Master menjalankan control plane: API dan autentikasi, scheduler dan controller, serta etcd. Master memvalidasi manifest, menjadwalkan workload, merekonsiliasi state, dan menerbitkan konfigurasi rute ke NGINX.

Komponen master dijalankan sebagai container OCI, bukan paket host. etcd dan API/controller dimulai sebagai container bootstrap oleh agent dari image cache lokal sebelum control plane tersedia, dengan datanya pada volume Btrfs bernama. Registry dan Vault menyusul dengan pola yang sama.

## Prasyarat

- Host Linux dengan systemd dan cgroup v2.
- Penyimpanan untuk etcd dengan backup terjadwal.
- Nama DNS/alamat stabil untuk endpoint API.

## Langkah bootstrap

1. **Pasang binary** `kontiner` pada host master.
2. **Inisialisasi state dan CA.** Siapkan etcd dan buat CA cluster untuk menandatangani sertifikat worker dan API.
   ```sh
   kontiner master init --data-dir /var/lib/kontiner
   ```
3. **Start API** ✅ sebagai unit systemd. API hanya melayani TLS 1.3. Sertifikat server diterbitkan dari CA cluster untuk nama di `--advertise`, lalu diterbitkan ulang otomatis saat start bila nama berubah atau sudah melewati dua pertiga masa berlaku.
   ```sh
   kontiner master serve --data-dir /var/lib/kontiner --listen :8443 --advertise kontiner.lab.example,10.0.0.5
   ```
   Setiap endpoint kecuali enrollment mewajibkan sertifikat client dari CA cluster. Otorisasi berdasarkan peran di sertifikat: `workers` (status node sendiri, perpanjangan), `operators` (node, token, semua operasi, metrik), `deployers` untuk CI (apply Box, melihat operasi apply, dan membatalkan apply miliknya sendiri), dan `monitoring` (hanya `/metrics` dan discovery target). Peran worker selalu ditetapkan master, sehingga CSR tidak bisa meminta peran lain.
4. **Terbitkan identitas operator, CI, dan Prometheus** ✅ di host master (pemegang kunci CA). Perintah ini dan `node token create` tetap bisa dijalankan saat `master serve` berjalan:
   ```sh
   kontiner master user create alice --role operator --out ~/.kontiner/alice
   kontiner master user create github-ci --role deployer --out ./github-ci
   kontiner master user create prometheus --role monitoring --out ./prometheus-discovery
   ```
   Masa berlaku default identitas deployer (CI) adalah 30 hari; peran lain 1 tahun. Ubah dengan `--valid-for`, misalnya `--valid-for 168h`, dalam rentang 1h sampai 8760h. Untuk CI produksi, batasi deployer ke Box tertentu dengan `--box NAMA` (bisa diulang).
5. **Terbitkan token enrollment pertama** untuk mendaftarkan worker.
   ```sh
   kontiner node token create --ttl 1h
   ```
   Token bersifat sekali pakai. Simpan untuk dipakai saat [setup worker](setup-worker.md).

## Verifikasi

```sh
kontiner context add lab --server https://kontiner.lab.example:8443 --credentials ~/.kontiner/alice
kontiner get nodes          # master sehat, belum ada worker
```

## Backup dan pemulihan

State control plane ✅ (node, operasi, revisi Box, assignment) disimpan di `master/state.json`. Hanya satu proses yang boleh membukanya: `master serve` kedua pada data dir yang sama ditolak.

```sh
kontiner master backup --out /backup/kontiner-state-$(date +%F).json   # aman saat master berjalan
systemctl stop kontiner-master
kontiner master restore --from /backup/kontiner-state-2026-12-14.json  # ditolak bila master masih berjalan
systemctl start kontiner-master
```

- Backup memverifikasi checksum dan ditulis dengan mode 0600.
- Restore memverifikasi checksum sebelum mengganti state.
- Restore selalu menaikkan epoch control plane di atas epoch snapshot maupun state yang diganti, sehingga assignment sebelum restore dapat dikenali sebagai usang.
- Worker menerima epoch control plane bersama daftar assignment dan mengirimnya kembali di setiap heartbeat dan laporan instance. Setelah restore, laporan dengan epoch lama ditolak (409 `stale_epoch`). Worker lalu mengambil ulang daftar assignment dalam putaran sync yang sama: instance yang di-assign setelah backup dihentikan, instance dari state hasil restore dijalankan, dan laporan berikutnya kembali diterima. Log worker mencatat `control plane restored (epoch A -> B)`.
- Agent versi lama belum mengirim epoch. Setelah restore, laporannya ditolak terus dan node tampil NotReady. Upgrade semua worker sebelum memakai restore.
- Kunci CA (`master/pki`) dan token (`master/tokens.json`) **tidak** termasuk backup state. Backup keduanya terpisah, ke lokasi yang lebih terlindungi.

Jadwalkan backup etcd, Vault, dan registry secara terpisah. Uji restore control plane secara terisolasi: hentikan assignment lama dan rekonsiliasi kepemilikan volume aktual sebelum mengizinkan penempatan baru. Lihat bagian pemulihan di [DESIGN.md](../DESIGN.md).

## HA (opsional)

Untuk ketersediaan tinggi, gunakan tiga anggota etcd, controller dengan pemilihan leader, dan endpoint API stabil di depan beberapa master. Mulai dari satu master untuk MVP.
