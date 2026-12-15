# Contoh PostgreSQL active/passive

[Manifest](postgres-active-passive.yaml) menjalankan PostgreSQL 17 di Box
`postgres-ha`. `pg-primary` menerima penulisan. `pg-standby` menyalin data awal
dengan `pg_basebackup`, lalu memakai streaming replication asinkron. Masing-masing
workload punya volume persisten sendiri. Kedua workload berkomunikasi di jaringan
Box; akses database dari luar Box perlu dikonfigurasi terpisah. [PostgreSQL streaming replication](https://www.postgresql.org/docs/17/warm-standby.html)

## Setup

Untuk demo satu host, setup sekaligus uji tulis dan baca lewat:

```sh
POSTGRES=1 scripts/setup-demo.sh
# Jika master dan worker demo sudah aktif:
scripts/setup-demo.sh postgres
```

Skrip membuat Secret dan memasang Box pada instalasi pertama. Pada pemanggilan
berikutnya, skrip memakai Box yang sudah ada dan mengulang uji tulis-baca jika
`pg-primary` masih aktif. Jika primary lama sudah diatur ke nol replika setelah
failover, skrip menampilkan status instance dan melewati uji.
Untuk setup manual atau dua worker, lanjutkan dengan langkah di bawah.

Pada instalasi pertama, uji menulis satu baris `hello-from-primary` ke tabel
`public.kontiner_replication_demo` di primary. Skrip kemudian membaca baris
dengan ID yang sama di standby, sambil memastikan standby masih dalam recovery.
Untuk mengulang uji sebelum failover, jalankan:

```sh
scripts/setup-demo.sh postgres-check
```

Setiap uji menampilkan SQL dan hasil kedua instance di terminal dan mencatatnya
ke `${DEMO_DIR:-$HOME/kontiner-demo}/postgres-check.log`. Log menampilkan query
`SELECT` sekali walau standby perlu beberapa percobaan untuk mengejar primary.
Jika standby belum dapat membaca baris setelah 60 detik, skrip melaporkan
kegagalan dan baris tetap tersimpan di primary.

Untuk uji kehilangan satu worker, siapkan dua worker dan tempatkan volume pada
node yang berbeda sebelum apply. Ganti nama worker sesuai `kt get nodes`.
Pada setup manual satu host, lewatkan dua perintah ini. Kedua workload tetap memakai
volume terpisah pada host yang sama.

```sh
kt volume create pg-primary-data --node worker-a --wait
kt volume create pg-standby-data --node worker-b --wait
```

Aturan replika di manifest memakai CIDR Kontiner standar `10.88.0.0/16`.
Sesuaikan baris `host replication` jika cluster memakai CIDR lain.

Untuk instalasi pertama, buat dua password dan simpan sebagai Secret Box.
Jalankan blok ini sekali untuk dua volume baru. Simpan kredensial di penyimpanan
rahasia jika akan dipakai klien. Mengganti isi Secret setelah bootstrap tidak
mengubah password role PostgreSQL yang sudah dibuat.

```sh
(
  set -eu
  umask 077
  creds=$(mktemp -d)
  trap 'rm -rf -- "$creds"' EXIT
  openssl rand -hex 32 > "$creds/admin"
  openssl rand -hex 32 > "$creds/replication"
  kt secret set postgres-ha pg-credentials \
    --from-file admin_password="$creds/admin" \
    --from-file replication_password="$creds/replication"
)
kt apply -f scripts/samples/postgres-active-passive.yaml --wait
kt get instances --box postgres-ha
```

## Verifikasi database

Gunakan ID instance dan kolom node dari `kt get instances -b postgres-ha`.
Jalankan perintah di host worker masing-masing. Untuk demo, ganti
`/var/lib/kontiner/runc` dengan `"$WORKER_DIR/runc"`, misalnya
`/mnt/btrfs/kontiner-demo/runc`. ID angka user mengikuti image PostgreSQL
17 Bookworm. Status `Ready` Kontiner menandai proses container sudah berjalan;
pakai SQL ini untuk memastikan database dan replikasi siap. [Definisi image](https://github.com/docker-library/postgres/blob/master/17/bookworm/Dockerfile)

```sh
sudo runc --root /var/lib/kontiner/runc exec --user 999:999 "$PRIMARY_ID" \
  psql -X -U postgres -d postgres -c 'SELECT usename, state, sync_state FROM pg_stat_replication;'
sudo runc --root /var/lib/kontiner/runc exec --user 999:999 "$STANDBY_ID" \
  psql -X -U postgres -d postgres -c 'SELECT pg_is_in_recovery(), pg_last_wal_replay_lsn();'
```

Primary seharusnya menampilkan `replicator`, `streaming`, dan `async`. Di standby,
`pg_is_in_recovery()` seharusnya `t` dan posisi replay WAL terisi. [Monitoring replikasi](https://www.postgresql.org/docs/17/warm-standby.html#STREAMING-REPLICATION)

## Failover manual

1. Untuk switchover terencana, jeda penulisan aplikasi. Catat
   `SELECT pg_current_wal_flush_lsn();` di primary dan tunggu sampai
   `pg_last_wal_replay_lsn()` di standby mencapai posisi itu. Jika primary
   gagal mendadak, transaksi yang belum tersalin dapat hilang karena replikasi
   berjalan asinkron. [Replikasi asinkron](https://www.postgresql.org/docs/17/warm-standby.html#STREAMING-REPLICATION)
2. Salin manifest dan set `spec.replicas: 0` untuk `pg-primary`. Apply salinan itu.
   Pastikan proses primary lama berhenti sebelum promosi. Jika worker lama tidak
   bisa dijangkau, fence host tersebut, misalnya dengan mematikannya lewat
   manajemen infrastruktur. Pertahankan `pg-primary` pada nol replika.
3. Di host standby, gunakan ID instance terkini untuk promosi dan verifikasi.

   ```sh
   sudo runc --root /var/lib/kontiner/runc exec --user 999:999 "$STANDBY_ID" \
     psql -X -U postgres -d postgres -c 'SELECT pg_promote(true, 60);'
   sudo runc --root /var/lib/kontiner/runc exec --user 999:999 "$STANDBY_ID" \
     psql -X -U postgres -d postgres -c 'SELECT pg_is_in_recovery();'
   ```

   Pindahkan koneksi penulisan ke `pg-standby` setelah `pg_promote` menghasilkan
   `t` dan `pg_is_in_recovery()` menghasilkan `f`. Gunakan hostname tersebut dari
   dalam Box. Untuk menambah redundansi kembali, buat standby baru dari primary
   yang sudah dipromosikan. Simpan manifest hasil failover sebagai konfigurasi
   deployment berikutnya. [Fungsi promosi PostgreSQL](https://www.postgresql.org/docs/17/functions-admin.html#FUNCTIONS-RECOVERY-CONTROL)
