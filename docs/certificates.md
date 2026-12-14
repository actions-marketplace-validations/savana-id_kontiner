# Sertifikat dan rotasi

**Status** — Logika penerbitan, perpanjangan, dan penyimpanan atomik sudah
diimplementasikan dan diuji (`internal/ca`, `internal/master`,
`internal/worker`). Endpoint API dan loop perpanjangan otomatis di agent
menunggu API master (KON-2.2).

## Jenis sertifikat

| Sertifikat | Diterbitkan oleh | Masa berlaku | Lokasi |
| --- | --- | --- | --- |
| CA cluster | `kontiner master init` | 10 tahun | `master/pki/ca.crt`, `ca.key` |
| Identitas worker (client mTLS) | Master, dari CSR worker | 1 tahun | `pki/current/worker.crt`, `worker.key` di worker |
| Server API | CA cluster | 1 tahun | master |
| TLS publik ingress | Penerbit eksternal, disimpan di Vault | Sesuai penerbit | Vault, dirender ke `/run/kontiner/ingress/<host>/` |

## Rotasi identitas worker (otomatis)

Worker memperpanjang sendiri setelah dua pertiga masa berlaku, yaitu sekitar
bulan ke-8 dari sertifikat 1 tahun. Sisa sepertiga masa berlaku menjadi ruang
retry jika master sedang tidak tersedia.

1. Worker membuat kunci baru dan CSR dengan nama node yang sama.
2. Worker mengautentikasi dengan sertifikat lama lewat mTLS dan mengirim CSR.
3. Master menerbitkan sertifikat baru hanya jika:
   - sertifikat lama ditandatangani CA cluster, berjenis client, dan masih
     berlaku;
   - nama di CSR sama dengan identitas yang diautentikasi, sehingga worker
     tidak bisa meminta identitas worker lain;
   - kunci di CSR berbeda dari kunci lama, sehingga setiap perpanjangan juga
     merotasi kunci;
   - node masih terdaftar dan **tidak fenced**. Worker fenced tidak bisa
     memperpanjang kredensialnya dan harus di-unfence dengan bukti stop
     terlebih dahulu.
4. Worker menulis kunci, sertifikat, dan CA sebagai generasi baru
   `pki/gen-<n>/` (fsync), lalu memindahkan symlink `pki/current` dengan satu
   rename atomik. Crash di tengah proses selalu menyisakan pasangan lengkap
   yang lama atau yang baru, tidak pernah kunci baru dengan sertifikat lama.
   Generasi sebelumnya disimpan untuk rollback.

Pantau metrik `kontiner_worker_certificate_expiry_timestamp_seconds` (panel
"Sisa masa sertifikat worker" di dashboard cluster). Buat alert bila sisa
kurang dari 60 hari, karena berarti perpanjangan otomatis gagal berulang:
`kontiner_worker_certificate_expiry_timestamp_seconds - time() < 60 * 86400`.

## Worker dengan sertifikat kedaluwarsa

Perpanjangan memerlukan sertifikat yang masih berlaku. Worker yang tidak
tersambung ke master sampai sertifikatnya habis (misalnya host mati sejak
sebelum jadwal perpanjangan hingga lewat masa berlaku) harus didaftarkan
ulang:

1. `kontiner node cordon <node>` dan drain bila masih ada instance.
2. Hapus node dari registry, terbitkan token baru
   (`kontiner node token create` ✅), lalu join ulang.

## Rotasi sertifikat server API

Terbitkan sertifikat server baru dari CA cluster, pasang di master, lalu
restart API. Worker memverifikasi lewat CA, jadi tidak ada perubahan di
worker. Jadwalkan bersamaan dengan pemeliharaan master, sebelum dua pertiga
masa berlaku.

## Rotasi CA cluster

CA berlaku 10 tahun. Rotasi CA memerlukan masa transisi dengan dua CA yang
dipercaya bersamaan. Mekanismenya **belum diimplementasikan**. Prosedur yang
direncanakan:

1. Buat CA baru. Distribusikan bundle kepercayaan berisi CA lama dan baru ke
   master dan semua worker.
2. Terbitkan sertifikat server API dari CA baru.
3. Biarkan setiap worker memperpanjang identitasnya ke CA baru, atau paksa
   perpanjangan per node.
4. Setelah semua identitas berasal dari CA baru, hapus CA lama dari bundle.

Mulai paling lambat satu tahun sebelum CA kedaluwarsa. Jika kunci CA bocor,
anggap semua identitas worker tidak dapat dipercaya: buat CA baru dan join
ulang semua worker.

## TLS publik ingress

Sertifikat publik disimpan di Vault. Agent ingress mengambilnya dengan policy
terpisah dan memantau masa berlakunya. Rotasi dilakukan dengan menulis versi
baru ke Vault. Ingress memvalidasi konfigurasi baru (`nginx -t`) sebelum
reload. Jika validasi gagal, konfigurasi lama tetap aktif. Lihat
[jaringan](networking.md).
