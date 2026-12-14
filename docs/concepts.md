# Konsep

**Status** — Rancangan. Lihat [DESIGN.md](../DESIGN.md) untuk detail arsitektur.

Kontiner mengelola workload container Linux pada cluster kecil. Operator berinteraksi lewat CLI `kontiner` yang berbicara ke API master. Objek berikut adalah satuan yang dikelola.

## Model objek

| Objek | Kegunaan |
| --- | --- |
| **Box** | Bundel bernama yang mengelompokkan beberapa objek (Volume, Workload, Service, Ingress) sebagai satu unit deploy. Di-apply, di-rollback, dan dihapus bersama. |
| **Workload** | Definisi aplikasi: image, jumlah replika, strategi rollout, referensi volume, dan konfigurasi scaling. |
| **Revision** | Snapshot konfigurasi deployment yang sudah di-resolve (termasuk image digest dan profil init). Dasar untuk rollback. |
| **Instance** | Satu eksekusi workload pada satu worker dengan ID unik, generasi, rootfs, namespace, cgroup, dan endpoint. |
| **Volume** | Data persisten (subvolume Btrfs) dengan satu pemilik dan maksimal satu attachment writable. |
| **Service** | Nama privat stabil yang mengarah ke kumpulan endpoint instance yang ready. |
| **Ingress** | Pemetaan hostname/path HTTP publik ke sebuah Service, dengan TLS. |
| **Operation** | Catatan operasi asinkron (fase, target, hasil, alasan gagal). Dikembalikan oleh mutasi. |

## Box

Box adalah satuan deploy utama bagi operator. Satu Box mengikat anggotanya sebagai bundel berversi.

- **Lingkup.** Box adalah satuan *apply dan lifecycle*, bukan batas *penempatan* atau *isolasi*. Box tidak memaksa anggotanya berada di worker yang sama dan bukan batas keamanan.
- **Keanggotaan.** Setiap anggota dimiliki tepat satu Box. Mutasi langsung pada anggota milik Box ditolak; ubah lewat apply atau rollback Box agar revisi tetap selaras.
- **Apply.** Membuat revisi Box yang mencatat anggota dan revisi tiap objek, lalu rollout berurutan: Volume, Workload, Service, Ingress, menunggu readiness anggota.
- **Rollback.** Mengembalikan seluruh anggota ke revisi Box sebelumnya sebagai satu operasi.
- **Delete.** Menghapus Workload, Service, dan Ingress anggota. Volume dilepas dari Box tanpa terhapus karena memiliki siklus hidup sendiri.

Lihat [Deploy sebuah Box](deploy-box.md) untuk contoh.

## Lifecycle instance

Apply menyimpan revisi yang diinginkan. Restart, stop/start, dan move selalu membuat instance dengan ID baru dari revisi yang sama; data pada volume bernama tetap bertahan. Probe startup, readiness, dan liveness menentukan kapan instance masuk Service dan kapan diganti.
