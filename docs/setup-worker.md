# Setup worker node

**Status** — Rancangan; perintah di bawah belum diimplementasikan.

Worker menjalankan runtime: menarik image, menyiapkan rootfs, mengatur namespace dan cgroup, memasang volume, menjalankan init, dan melaporkan status ke master. Peran NGINX ingress dapat digabung dengan worker aplikasi pada cluster awal.

## Prasyarat

- Host Linux dengan systemd dan cgroup v2 dengan subtree terdelegasi.
- `runc` dan tooling OCI.
- Btrfs untuk subvolume volume dan snapshot.
- Rentang UID/GID yang konsisten antar-worker agar volume dapat dipindah.
- Konektivitas ke API master, registry, dan Vault.

## 1. Provisioning host

Pasang dependensi, lalu jalankan preflight untuk memverifikasi systemd, cgroup v2, runc, Btrfs, dan jaringan.

```sh
kontiner worker preflight
```

Perbaiki setiap temuan sebelum melanjutkan. Worker yang gagal preflight akan terlihat oleh master dengan alasan penolakan.

## 2. Join ke cluster

Daftarkan worker memakai token enrollment dari [setup master](setup-master.md). Worker membuka koneksi mTLS ke API dan menerima sertifikat yang dapat dirotasi.

```sh
kontiner node join \
  --server https://kontiner.lab.example \
  --token <TOKEN_ENROLLMENT> \
  --name worker-a \
  --label zone=lab
```

## 3. Verifikasi

Dari host dengan context operator:

```sh
kontiner get nodes
kontiner describe node worker-a
```

Node harus tampil sebagai ready dan siap menerima assignment.

## Operasi node

| Perintah | Efek |
| --- | --- |
| `kontiner node cordon worker-a` | Hentikan penempatan baru; instance yang berjalan tetap hidup. |
| `kontiner node drain worker-a` | Pindahkan workload stateless; tampilkan volume stateful yang masih perlu `kontiner move`. |
| `kontiner node label worker-a key=value` | Perbarui label untuk penjadwalan. |

Upgrade worker dilakukan satu node setiap kali: cordon, drain, upgrade, lalu kembalikan ke pool setelah kapasitas pengganti dipastikan.
