# Setup master

**Status** — Rancangan; perintah di bawah belum diimplementasikan.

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
   kontiner master init --data-dir /var/lib/kontiner --advertise https://kontiner.lab.example
   ```
3. **Start API dan controller** sebagai unit systemd. API melayani mTLS; controller menjalankan rekonsiliasi dan operasi asinkron.
4. **Terbitkan token enrollment pertama** untuk mendaftarkan worker.
   ```sh
   kontiner node token create --ttl 1h
   ```
   Token bersifat sekali pakai. Simpan untuk dipakai saat [setup worker](setup-worker.md).

## Verifikasi

```sh
kontiner context add lab --server https://kontiner.lab.example
kontiner login --context lab
kontiner get nodes          # master sehat, belum ada worker
```

## Backup dan pemulihan

Jadwalkan backup etcd, Vault, dan registry secara terpisah. Uji restore control plane secara terisolasi: hentikan assignment lama dan rekonsiliasi kepemilikan volume aktual sebelum mengizinkan penempatan baru. Lihat bagian pemulihan di [DESIGN.md](../DESIGN.md).

## HA (opsional)

Untuk ketersediaan tinggi, gunakan tiga anggota etcd, controller dengan pemilihan leader, dan endpoint API stabil di depan beberapa master. Mulai dari satu master untuk MVP.
