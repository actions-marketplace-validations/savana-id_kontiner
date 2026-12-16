# Deploy sebuah Box

**Status** — Format manifest, validasi, `kt apply` (`--dry-run`, `--wait`, `--output json`), `operation get|wait|abort`, `describe box`, `get boxes`, `rollback box`, `delete box`, `volume create`, dan controller rollout di master (Workload, readiness Service, pengakuan Ingress) sudah tersedia (✅). Worker dan controller ingress memakai API assignment, status instance, serta konfigurasi/ack ingress. Controller ingress adalah Traefik yang dipasang dengan `kt setup traefik` (lihat [Jaringan](networking.md#ingress-publik-dan-tls)); tanpa Traefik, rollout Box dengan Ingress menunggu pengakuan ingress.

Box adalah satuan deploy: satu bundel yang mengelompokkan Volume, Workload, Service, dan Ingress sehingga di-apply, di-rollback, dan dihapus bersama. Lihat [Konsep](concepts.md#box) untuk lingkup Box.

## 1. Volume

Volume yang didaftarkan sebagai anggota Box dibuat otomatis saat `kt apply`: bila belum ada di node mana pun, master memilih node untuk workload yang memasangnya, meminta worker di node itu membuat volume, lalu menempatkan workload setelah worker melaporkan volume tersebut (beberapa detik). Selama menunggu, `kt describe box` menampilkan "waiting for volume ... to be created". Bila volume sudah ada, workload ditempatkan di node pemiliknya.

Volume memiliki siklus hidup sendiri: tetap ada saat Box dihapus, dan apply berikutnya memakai volume yang sama. Untuk memilih node sendiri, buat volume lebih dulu:

```sh
kt volume create notes-data --node worker-a --wait
kt get vol      # STATUS "Creating on worker-a", lalu "Ready"
```

Nama yang sama di node lain ditolak (409).

## 2. Tulis manifest

Satu file `notes.yaml` dengan dokumen Box diikuti anggotanya.

```yaml
apiVersion: kontiner.io/v1alpha1
kind: Box
metadata:
  name: notes
spec:
  members:
    - { kind: Volume, name: notes-data }
    - { kind: Workload, name: notes }
    - { kind: Service, name: notes }
    - { kind: Ingress, name: notes }
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata:
  name: notes
spec:
  image: registry.lab.example/notes:1.0
  replicas: 1
  resources:
    requests: { cpu: 250m, memory: 128Mi }
    limits: { cpu: 500m, memory: 256Mi, pids: 128 }
  volumes:
    - { name: notes-data, mountPath: /var/lib/notes }
  readiness: { path: /ready, port: 3000 }
  init:
    profile: web-defaults
    command: ["/app/notes", "prepare"]
    timeout: 30s
  secrets:
    - { ref: kv/notes, mountPath: /run/secrets/notes }
  scaling: { mode: verticalRecommend }
---
apiVersion: kontiner.io/v1alpha1
kind: Service
metadata:
  name: notes
spec:
  workload: notes
  protocol: http
  port: 8080
  targetPort: 3000
---
apiVersion: kontiner.io/v1alpha1
kind: Ingress
metadata:
  name: notes
spec:
  host: notes.lab.example
  path: /
  service: notes
  tlsRef: notes-tls        # Secret Box ini dengan kunci tls.crt dan tls.key
```

### User proses

Workload berjalan tanpa capability Linux. Proses memakai `USER` dari image, atau root di dalam user namespace bila image tidak menetapkannya. Root tanpa capability tidak dapat berganti user. Karena itu, image yang mulai sebagai root lalu menurunkan haknya sendiri dengan `gosu`, `su-exec`, atau `setpriv` gagal saat start. Contohnya image resmi Redis, Postgres, dan MySQL, yang biasanya keluar dengan kode 127 atau 1. Tetapkan user langsung di Workload:

```yaml
spec:
  image: docker.io/library/redis:7-alpine
  user: redis          # nama, uid, nama:grup, atau uid:gid dari /etc/passwd dan /etc/group image
```

Volume baru mengikuti pemilik dan mode direktori mount path di image. Pada image di atas, `/data` sudah dimiliki `redis`.

### Env dan berkas konfigurasi

```yaml
spec:
  env:
    - { name: LOG_LEVEL, value: info }      # menimpa nilai dari image dengan nama yang sama
    - { name: DATABASE_HOST, value: postgres.shop }
  files:
    - path: /etc/notes/notes.conf           # dipasang read-only
      content: |
        listen = 0.0.0.0:3000
```

- `env` menambah variabel lingkungan di atas env image; nama yang sama memakai nilai Workload. Nama berupa huruf, angka, dan `_` (tidak diawali angka), maksimal 128 entri dan 64 KiB.
- `files` memasang berkas kecil read-only di setiap instance, maksimal 64 berkas dan 256 KiB per Workload, tidak boleh di dalam mount volume.
- Mengubah `env` atau `files` adalah perubahan spec: instance diganti lewat rollout biasa.
- Keduanya tersimpan di revisi Box dan dapat dibaca siapa pun yang boleh membaca Box itu. Pakai `secrets:` untuk referensi Secret ketika KON-3.6 tersedia. Nilai dari Vault akan masuk melalui plugin KON-3.8.

### Command dan args

`command` menggantikan `ENTRYPOINT` image dan `args` menggantikan `CMD`. Bila hanya `command` yang diisi, `CMD` image ikut diabaikan.

```yaml
spec:
  image: registry.lab.example/notes:1.0
  command: [/app/notes]
  args: [serve, --port, "3000"]
```

### CronJob

CronJob menjalankan satu instance sekali jalan menurut jadwal cron. Jalankan dianggap berhasil bila prosesnya keluar dengan kode 0. Daftarkan sebagai anggota Box seperti Workload.

```yaml
apiVersion: kontiner.io/v1alpha1
kind: Box
metadata: {name: notes}
spec:
  members:
    - { kind: Workload, name: notes }
    - { kind: CronJob, name: cleanup }
---
apiVersion: kontiner.io/v1alpha1
kind: CronJob
metadata: {name: cleanup}
spec:
  schedule: "0 2 * * *"          # menit jam tanggal bulan hari; juga @hourly, @daily, @weekly, @monthly
  timeZone: Asia/Jakarta         # bawaan UTC
  concurrencyPolicy: Forbid      # Forbid (bawaan) | Allow | Replace
  startingDeadline: 5m           # bawaan 5m
  activeDeadline: 1h             # bawaan 1h
  history: 3                     # bawaan 3, maksimal 20
  suspend: false
  job:
    image: registry.lab.example/notes:1.0
    command: [/app/notes, cleanup]
    env:
      - { name: DATABASE_HOST, value: postgres.notes }
    resources:
      requests: { cpu: 100m, memory: 64Mi }
```

- **Jadwal.** Master menghitung jadwal. CronJob baru tidak langsung berjalan, tetapi menunggu jadwal berikutnya. Bila beberapa jadwal terlewat (misalnya master mati), hanya yang terakhir yang dijalankan, dan hanya bila belum lewat `startingDeadline`. Selebihnya dicatat `Skipped`.
- **Tempat.** Setiap jalankan ditempatkan seperti instance Workload, berdasarkan request CPU dan memori. Bila belum ada node yang muat, master mencoba lagi setiap putaran sampai `startingDeadline`. Alasannya tampil di kolom NEXT pada `kt get cronjobs`.
- **Tumpang tindih.** `Forbid` melewati jadwal baru selama jalankan sebelumnya masih berjalan, `Allow` menjalankan keduanya, dan `Replace` menghentikan yang lama.
- **Batas waktu.** Jalankan yang melewati `activeDeadline` dihentikan dan dicatat `Failed`. Tidak ada percobaan ulang; jalankan berikutnya mengikuti jadwal.
- **Riwayat dan log.** Jalankan yang selesai tetap tercatat, beserta lognya, sampai melewati `history` per hasil (berhasil, gagal). Lihat dengan `kt get cronjobs`, `kt get instances --box notes`, dan `kt logs wk cleanup` atau `kt logs ins ID`.
- **Perubahan.** Mengubah CronJob lewat `kt apply` berlaku untuk jalankan berikutnya; yang sedang berjalan dibiarkan selesai. Rollout Workload tidak menyentuh jalankan CronJob. Menghapus CronJob dari Box menghentikan jalankannya dan menghapus riwayatnya.
- **Batasan.** `job` adalah spec Workload tanpa `replicas`, `volumes`, `readiness`, `init`, `scaling`, `rollout`, dan `progressDeadline`. Volume belum didukung karena volume hanya boleh punya satu penulis. Nama CronJob tidak boleh sama dengan nama Workload di Box yang sama. Jalankan memakai jaringan Box, jadi dapat menghubungi `WORKLOAD.BOX`.

## 3. Apply

```sh
kt apply -f notes.yaml --dry-run   # validasi tanpa perubahan
kt apply -f notes.yaml --wait      # rollout Volume → Workload → Service → Ingress
```

Apply Box mengembalikan satu ID operasi yang mengagregasi operasi tiap anggota. `--wait` menunggu hasil; timeout CLI tidak membatalkan operasi. Lanjutkan pemantauan dengan `kt operation wait OP_ID`.

Manifest divalidasi lengkap di sisi client sebelum dikirim, lalu sekali lagi di master. Field yang salah ketik ditolak, bukan diabaikan, dan semua masalah dilaporkan sekaligus.

### Cara rollout berjalan

Anggota dikonvergensikan berurutan: Volume, Workload, Service, lalu Ingress. Operasi baru `Succeeded` bila semua anggota siap:

| Anggota | Siap bila |
| --- | --- |
| Volume | ada (siklus hidupnya terpisah dari Box) |
| Workload | semua replika revisi target `Ready`, tidak ada instance lama tersisa |
| Service | minimal satu endpoint ready dari revisi target |
| Ingress | controller ingress sudah menerapkan (ack) generasi konfigurasi yang merutekan Ingress itu ke backend ready revisi target |

- **Workload tanpa volume.** Diatur `rollout.maxSurge` (default 1) dan `rollout.maxUnavailable` (default 0):
  ```yaml
  spec:
    rollout: { maxSurge: 1, maxUnavailable: 0 }
    progressDeadline: 10m   # default 10m, 30s–24h
  ```
  - Jumlah instance, termasuk yang sedang berhenti, tidak pernah melebihi `replicas + maxSurge`.
  - Instance ready tidak pernah kurang dari `replicas - maxUnavailable`. Instance yang sedang berhenti atau belum ready dihitung tidak tersedia.
  - Dengan default, bila kapasitas tidak cukup untuk surge, rollout **menunggu** dan gagal saat tenggat dengan alasan "no capacity to surge". Instance tidak diturunkan.
  - `maxUnavailable: 1` mengizinkan penggantian satu per satu tanpa ruang surge. Pada workload satu replika, ini berarti downtime.
- **Workload bervolume (single writer).** Instance lama dihentikan dulu. Instance baru baru dijadwalkan ke node pemilik volume setelah ada **bukti**: worker melaporkan `Stopped` dengan volume ter-unmount, atau bukti stop yang diterima saat unfence mencakup instance dan volumenya. Flag fenced atau node yang hilang saja **bukan** bukti.
- **Instance dengan spec sama dipertahankan.** Instance yang spec Workload-nya identik dengan target dianggap terkini, apa pun revisi pembuatnya. Apply yang hanya mengubah Service/Ingress, atau rollback ke isi yang sedang berjalan, tidak me-restart apa pun.
- **Gagal dan abort memulihkan.** Penyebab gagal: instance revisi target `Failed`, replika tak terjadwal tanpa jalan maju, atau tenggat lewat. Saat gagal atau di-abort, controller mengonvergensikan Box kembali ke **revisi sukses terakhir** dengan aturan yang sama, termasuk menjalankan ulang instance lama yang sempat dihentikan. Setelah itu operasi selesai `Failed`/`Aborted` dengan alasan, mis. "…; restored revision 2 (last successful)". Tanpa revisi sukses sebelumnya, instance Box dihentikan.
- **Desired vs. aktual.** Revisi gagal tetap tercatat sebagai desired state. `kt describe box NAME` menampilkan revisi desired, revisi sukses terakhir, operasi terakhir, dan instance aktual. Untuk menyelaraskan, jalankan rollback eksplisit `kt rollback box NAME [--to-revision N] --wait`. Rollback dicatat sebagai revisi baru berisi isi revisi tersebut.
- **Menghapus Box.** `kt delete box NAME [--wait]` (hanya peran operator) menghapus desired state saat itu juga, sehingga Box hilang dari `get boxes` dan rutenya ditarik. Bila Box punya Ingress, instance baru dihentikan setelah ingress mengakui konfigurasi tanpa rute tersebut. Instance bervolume baru dilupakan setelah worker mengonfirmasi volume dilepas. Volume tetap ada, begitu juga riwayat revisi: `apply` berikutnya untuk nama yang sama melanjutkan nomor revisi. Delete tidak bisa di-abort; untuk mengembalikan Box, apply lagi setelah selesai.
- **Efek abort pada desired state:** abort, juga saat masih `Pending`, tidak membatalkan pencatatan revisi. Record Box tetap menunjuk revisi yang dibatalkan, sedangkan revisi sukses terakhir yang berjalan. Pakai `rollback box` untuk menyelaraskan.
- **Revisi terikat ke operasi:** setiap operasi apply menyimpan revisi yang di-rollout-nya (`ref`, mis. `notes@4`). `operation wait` dan Action menampilkan revisi tersebut meskipun apply lain sudah tercatat sesudahnya.
- **Idempotency key** terikat ke digest bundle dan identitas pemanggil. Retry dengan kunci dan isi yang sama mengembalikan operasi yang sama. Kunci sama dengan isi berbeda ditolak (409). Kunci milik pemanggil lain tidak pernah dianggap replay.
- **Crash master di tengah apply:** riwayat revisi ditulis dulu, lalu record Box, lalu pengikatan operasi. Retry dengan kunci yang sama menuntaskan apply yang terputus. Tanpa retry, operasi yang tak terikat ke revisi digagalkan controller setelah 1 menit. Nomor revisi tidak pernah dipakai ulang.
- **Status worker** disimpan di dalam record assignment-nya dengan compare-and-swap. Status hanya diterima untuk instance di node itu dengan placement generation yang sama. Controller hanya memercayainya bila dilaporkan pada fence epoch node saat ini dan node tidak di-fence. Laporan lain ditolak dan agent wajib menghentikan instance tersebut.
- **Belum ada self-healing kontinu:** controller hanya bekerja di dalam operasi. Instance yang mati setelah rollout sukses belum diganti otomatis.

Hanya satu operasi per Box yang boleh berjalan. Apply kedua ditolak (kode 5) sampai operasi pertama selesai atau dibatalkan dengan `kt operation abort OP_ID`. Apply dengan isi identik tidak membuat revisi baru, tetapi tetap membuat operasi agar Box dikonvergensikan. Setiap apply membawa `Idempotency-Key` acak. Kegagalan jaringan dicoba ulang dengan kunci yang sama, sehingga tidak ada apply ganda.

## 4. Periksa status

```sh
kt describe box notes      # ✅ revisi desired, sukses terakhir, instance aktual
kt operation get OP_ID     # ✅ kemajuan dan alasan gagal
kt logs notes                   # ✅ log terbaru semua instance Box (wk NAME, ins ID)
kt exec notes-notes-1a2b3c4d -- cat /etc/resolv.conf   # ✅ jalankan perintah di dalam instance
```

`kt exec ID -- PERINTAH [ARG...]` menjalankan perintah di dalam instance yang
sedang berjalan, di worker mana pun, lalu mencetak stdout dan stderr-nya. `kt`
keluar dengan exit code perintah itu. Seperti `kt logs`, permintaan lewat master:
worker mengambilnya dengan long poll dan menjalankan `runc exec` di namespace
container, sebagai user dan direktori kerja proses container. Tanpa terminal dan
tanpa stdin: perintah berjalan sampai selesai, paling lama `--timeout` (default
30s, maksimal 10m), dan output dibatasi 320 KiB per stream. Hanya identitas
operator yang boleh, dan master mencatat setiap exec di lognya (`audit: exec in
...`). Opsi seperti `--timeout` ditulis sebelum ID instance.

## 5. Rollback dan delete

```sh
kt rollback box notes --wait   # ✅ kembalikan seluruh anggota ke revisi sukses terakhir
kt delete box notes            # hapus Workload/Service/Ingress; Volume tetap ada
```

Untuk menghapus data, hapus volume secara eksplisit: `kt volume delete notes-data`.

## Deploy dari CI

Salin [workflow deploy](../examples/github-actions/deploy.yml) ke `.github/workflows/deploy.yml` di repo aplikasi. Simpan manifest Box di `deploy/box.yaml` dengan image yang sudah dipublikasikan ke registry yang dapat diakses node Kontiner. Setiap push ke `main` menjalankan deploy dan menunggu hasil rollout.

Buat environment `production` di GitHub dan isi empat secret pada contoh di bawah. Untuk runner yang dikelola GitHub, `KONTINER_SERVER` harus berupa URL HTTPS yang dapat dijangkau dari runner. Untuk API internal, gunakan runner self-hosted yang dapat menjangkau API tersebut. Runner self-hosted juga dapat memakai input `context` yang sudah dikonfigurasi di host runner sebagai pengganti empat input koneksi.

```yaml
- id: deploy
  uses: savana-id/kontiner/actions/kontiner-deploy@v0.1.0
  with:
    kontiner-version: v0.1.0        # rilis Kontiner yang dijalankan, wajib eksplisit
    manifest: deploy/box.yaml
    server: ${{ secrets.KONTINER_SERVER }}
    ca-cert: ${{ secrets.KONTINER_CA_CERT }}
    client-cert: ${{ secrets.KONTINER_CLIENT_CERT }}
    client-key: ${{ secrets.KONTINER_CLIENT_KEY }}
    timeout: 10m
```

Action diuji di runner GitHub terhadap master Kontiner dengan agent tersimulasi. Manifest untuk lab pengujian ada di [examples/github-actions/box.yaml](../examples/github-actions/box.yaml).

Cara kerja action:
1. Mengunduh `kt` dan `kontiner-deploy` untuk arsitektur runner (amd64 atau arm64) dari rilis `kontiner-version`.
2. Memverifikasi keduanya terhadap `SHA256SUMS` rilis itu. Tidak ada yang dieksekusi sebelum checksum cocok.
3. Memastikan `kt version` sama dengan versi yang diminta.
4. Menjalankan `kt apply -f <manifest> --wait --output json`.

Output step:
- `operation-id`
- `box`
- `status`: `Succeeded`, `Failed`, `Aborted`, `Running` (bila timeout), atau `Error`
- `timed-out`

Action juga menulis tabel status anggota di ringkasan job.

Setiap run memakai direktori sementara baru (`mktemp -d`), jadi runner self-hosted tidak memakai ulang binary dari job sebelumnya. Langkah terakhir action (`if: always()`) menghapus direktori itu.

Teks dari CLI dan API dicetak di antara `::stop-commands::` dengan token acak. Karena itu teks tersebut tidak bisa menjadi workflow command, misalnya `::error::` atau `::add-mask::`.

| Input | Wajib | Keterangan |
| --- | --- | --- |
| `manifest` | ya | Path manifest Box |
| `kontiner-version` | ya | Tag rilis eksplisit, misalnya `v0.1.0`. `latest` ditolak. |
| `server` | ya, kecuali `context` | URL `https://` API |
| `ca-cert`, `client-cert`, `client-key` | bersama `server` | PEM dari secret. Lihat cara menerbitkannya di bawah tabel. |
| `context` | tidak | Context CLI yang sudah dikonfigurasi di runner self-hosted |
| `timeout` | tidak | Default `15m`. Timeout tidak membatalkan operasi. Step gagal, `operation-id` tetap diisi, dan disertai petunjuk `kt operation wait <ID>`. |
| `download-url` | tidak | Mirror `https://` aset rilis, misalnya untuk runner tanpa akses GitHub. Isinya tetap diverifikasi dengan `SHA256SUMS`. Mirror `file://` hanya untuk pengujian atau runner tepercaya, dan harus diizinkan dengan env `KONTINER_TRUSTED_FILE_MIRROR=true`. |

Menerbitkan kredensial CI:

```sh
kt master user create github-ci-hello --role deployer --box hello --valid-for 168h --out ci/
```

- `--box` (bisa diulang) membatasi identitas ke Box tersebut. Identitas itu tidak bisa apply, melihat, rollback, atau melihat operasi Box lain (API menjawab 403/404). Tanpa `--box`, identitas berlaku untuk semua Box; ini cukup untuk lab saja.
- Sertifikat deployer berlaku 30 hari secara default, cocok untuk lab. Untuk CI produksi, pakai umur lebih pendek (`--valid-for`, antara 1h dan 8760h) dan `--box`.
- Ganti kedua secret client sebelum sertifikat kedaluwarsa.
- Peran deployer hanya bisa apply, melihat operasi apply, dan membatalkan operasinya sendiri.
- Ketiga PEM ditulis ke direktori sementara privat (0700/0600), dihapus setelah selesai, dan tidak pernah masuk argumen atau log.

Gunakan `concurrency` per Box di workflow. Dengan begitu push berikutnya menunggu, alih-alih gagal dengan kode 5 karena operasi lain masih berjalan.

### Merilis action ke Marketplace

Gunakan rilis `vX.Y.Z` yang memuat `action.yml` di root dan sudah lulus **Action e2e**. Di [GitHub Releases](https://github.com/savana-id/kontiner/releases), buka formulir rilis untuk tag tersebut, pilih **Publish this Action to the GitHub Marketplace**, lalu pilih kategori **Deployment**. Akun pemilik repo perlu menerima Marketplace Developer Agreement, dan publikasi memerlukan autentikasi dua faktor. [Dokumentasi GitHub Marketplace](https://docs.github.com/en/actions/how-tos/create-and-publish-actions/publish-in-github-marketplace)

Setelah `v1` dipromosikan, pemanggilan action dari root memakai `uses: savana-id/kontiner@v1` dengan input yang sama seperti di atas. Gunakan SHA commit rilis sebagai ref untuk memin versi action secara tetap.

- Tag rilis `vX.Y.Z` menerbitkan binary CLI dan `kontiner-deploy` beserta `SHA256SUMS` (`release.yml`).
- Tag `v1` adalah tag bergerak untuk action. Tag ini tidak memicu rilis binary.
- Konfigurasikan **Required reviewers** pada environment `action-release` di pengaturan repo sebelum promosi pertama. Kemudian jalankan **Promote action tag** (`promote-action.yml`) dengan `release: vX.Y.Z`. Setelah disetujui, workflow akan:
  - menolak pre-release,
  - memeriksa bahwa rilis punya kelima aset (dua `kt`, dua `kontiner-deploy`, `SHA256SUMS`),
  - memeriksa bahwa `action-e2e` hijau pada commit tag itu,
  - baru kemudian memindahkan `v1`.

Perubahan yang merusak input atau output action berarti `v2`.

### Kontrak `kt apply --wait --output json`

Didefinisikan di `internal/deploy` dan wajib diikuti implementasi `apply`:

| Kode keluar | Arti | JSON di stdout |
| --- | --- | --- |
| 0 | Operasi `Succeeded` | ya |
| 1 | Operasi `Failed` atau `Aborted` | ya |
| 2 | Manifest atau argumen tidak valid, tidak ada yang di-apply | tidak |
| 3 | `--timeout` habis, operasi tetap berjalan | ya (`phase` saat itu) |
| 4 | API tidak terjangkau atau autentikasi gagal | tidak |
| 5 | Operasi lain sedang berjalan pada Box ini, tidak ada yang di-apply | tidak |

```json
{"operationId":"op-7","box":"notes","revision":4,"phase":"Succeeded","reason":"",
 "members":[{"kind":"Workload","name":"notes","phase":"Succeeded","reason":""}]}
```

