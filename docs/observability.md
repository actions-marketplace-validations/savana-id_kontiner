# Observability

**Status** — Rancangan. Lihat [DESIGN.md](../DESIGN.md) untuk detail.

Kontiner menyatukan log dan metrik di Grafana. Prometheus, Grafana Loki, dan Grafana berjalan sebagai Box Kontiner (container OCI) dengan storage dan retensi mandiri pada volume Btrfs bernama sehingga dapat dipulihkan dari kondisi kosong.

## Pasang dengan satu perintah

`kt setup monitoring` adalah perintah bawaan Kontiner dan dapat dipakai tanpa memasang plugin Vault.

```sh
kt setup monitoring --master-url https://10.0.0.5:9433
```

Perintah ini memasang Box `monitoring`: Grafana Loki, Prometheus, dan Grafana dari image publik (tanpa build), masing-masing dengan volume sendiri (`loki-data`, `prometheus-data`, `grafana-data`, dibuat otomatis saat apply). Konfigurasi dikirim sebagai `files:` workload (berkas read-only di dalam container). Grafana sudah berisi datasource Prometheus dan Loki serta dashboard bawaan di folder Kontiner. Setelah selesai, perintah mencetak URL Grafana (`http://IP-WORKER:30300`), user `admin`, dan password-nya.

- **Log otomatis.** Service `loki` adalah NodePort (default 30310). Selama Box `monitoring` punya NodePort itu, master memberitahu setiap worker, dan agent worker mengirim log setiap instance ke Loki lewat `127.0.0.1:30310` tanpa `kt worker ship-logs`. Posisi kirim disimpan per instance (`loki-checkpoint.json`), jadi restart agent atau Loki yang mati sebentar hanya menunda pengiriman.
- **Metrik master.** Dengan `--master-url` (alamat API yang bisa dijangkau instance dan tercantum di sertifikat API), Prometheus men-scrape `/metrics` master dengan identitas `monitoring` yang diterbitkan master (`POST /api/v1/monitoring/credentials`, hanya operator). Tanpa `--master-url`, context server dipakai, kecuali alamat loopback.
- **Aman diulang.** Password Grafana dan identitas Prometheus dibaca kembali dari Box yang ada, jadi menjalankan ulang tanpa perubahan tidak me-restart apa pun. Upgrade Kontiner yang menaikkan versi image akan me-roll Box saat perintah dijalankan lagi. `--print` menampilkan manifest tanpa menerapkannya.
- `monitoring` adalah **Box sistem**: hanya operator yang dapat membaca, menerapkan, me-rollback, menghapus, atau membaca log-nya. Identitas deployer, termasuk yang tidak dibatasi ke Box tertentu, tidak melihatnya di `kt get` dan ditolak saat apply; `kt master user create --role deployer --box monitoring` ditolak.
- Password Grafana dan kunci identitas monitoring tersimpan di revisi Box (hanya dapat dibaca operator). Ganti password di Grafana bila perlu; `kt setup monitoring` tetap mencetak password awal.

Pada demo satu mesin: `MONITORING=1 scripts/setup-demo.sh up`, atau `scripts/setup-demo.sh monitoring` pada demo yang sudah berjalan.

## Log

- Agent menangkap stdout/stderr per instance dengan buffer lokal, batas ukuran, dan retensi.
- Log dikirim ke **Grafana Loki** dengan label indeks `workload`, `worker`, dan `box`. Field `instance`, `revision`, dan `operation` memakai structured metadata. Konfigurasikan Loki dengan indeks TSDB, skema v13 atau lebih baru, dan `allow_structured_metadata: true`. [Dokumentasi structured metadata](https://grafana.com/docs/loki/latest/get-started/labels/structured-metadata/)
- `kt logs` menampilkan log terbaru langsung dari worker lewat master, tanpa Loki dan tanpa `sudo`. Master meneruskan permintaan ke worker yang menjalankan instance (worker mengambilnya lewat long poll, karena hanya worker yang membuka koneksi ke master), lalu menggabungkan jawabannya urut waktu. Default-nya 100 baris terbaru **per instance** (`--limit`), digabung urut waktu, jadi instance yang ramai tidak menggeser log instance yang sepi; `--since 10m` membatasi rentang waktu.

```sh
kt logs notes                        # semua instance Box notes, tiap baris diawali [INSTANCE]
kt logs wk notes                     # semua instance Workload notes (juga: workload, wl)
kt logs ins notes-notes-1a2b3c4d     # satu instance (juga: instance, inst); ID dari kt get inst -b notes
kt logs notes --since 10m --limit 50
kt logs notes -f                     # ikuti baris baru (--follow) sampai Ctrl-C
```

  Dengan `-f`/`--follow`, `kt logs` terus menampilkan baris baru, termasuk dari instance yang baru start (rollout, restart). Setiap baris hanya muncul sekali. Bila master tidak bisa dihubungi, `kt logs` mencoba lagi. `-f` tidak bisa dipakai dengan `--local-dir` atau `--loki-url`.

  Operator membaca semua Box; deployer hanya Box yang boleh ia pakai. Instance yang sudah dihapus master tidak bisa dibaca lewat jalur ini; gunakan Loki. Worker yang tidak melapor ke master dilaporkan per instance (kode keluar 1), baris dari worker lain tetap ditampilkan.

- Dengan `--loki-url` (atau `KONTINER_LOKI_URL`), `kt logs` membaca riwayat dari Loki, termasuk instance yang sudah tidak ada. Default-nya satu jam terakhir dan maksimal 100 record, ditampilkan dari lama ke baru. [API query Loki](https://grafana.com/docs/loki/latest/reference/loki-http-api/#query-logs-within-a-range-of-time)

```sh
export KONTINER_LOKI_URL=https://loki.example.internal
kt logs notes --since 1h --limit 100
kt logs ins inst-018 --since 20m
```

### Saat master atau Loki tidak tersedia

Query Loki melaporkan kegagalan dan keluar dengan kode nonzero. Tanpa master,
log yang masih tersimpan dapat dibaca langsung di worker pemilik log (sebagai
root) dari direktori instance:

```sh
sudo kt logs --local-dir /var/lib/kontiner/instances/inst-018/logs --since 1h
```

### Retensi dan secret

Buffer worker menggunakan rotasi ukuran dan jumlah segmen. Batas default buffer
adalah lima segmen sekitar 1 MiB per instance. Riwayat Loki mengikuti kebijakan
retensi deployment. Aktifkan retensi pada Compactor, tetapkan
`limits_config.retention_period`, dan simpan direktori kerja Compactor pada
volume persisten. Penyimpanan lokal dapat lebih singkat daripada riwayat Loki.
[Retensi Loki](https://grafana.com/docs/loki/latest/operations/storage/retention/)

Cegah nilai secret masuk ke stdout/stderr, event, manifest, dan backup. Aplikasi
membaca secret dari mount dan menghindari dump konfigurasi, header autentikasi,
serta output debug yang memuat kredensial. Karena shipper mengirim baris log
sebagaimana diterima, redaksi dilakukan sebelum aplikasi menulis log.

### Replay log worker

Untuk memverifikasi jalur pengiriman dari direktori instance yang sudah berisi
`console.log` dan segmen rotasinya, jalankan di worker Linux:

```sh
kt worker ship-logs --log-dir /var/lib/kontiner/logs/inst-018 \
  --loki-url https://loki.example.internal --workload notes \
  --worker worker-a --instance inst-018
```

Tambahkan `--follow` untuk menunggu record baru dan retry dengan backoff.
Checkpoint `loki-checkpoint.json` disimpan di direktori log setelah Loki
mengonfirmasi batch. Jika respons hilang, replay dapat mengirim ulang batch.
Jika log sudah terhapus oleh retensi, perintah melaporkan gap dan melanjutkan
dari segmen tertua yang masih tersedia. Perintah ini berjalan terpisah dari
agent sampai lifecycle instance menghubungkan pengiriman log secara otomatis.

## Metrik

- **Exporter Kontiner bawaan** pada master dan agent mengekspos metrik domain dalam format Prometheus: workload, instance, volume, move, operation, scheduler, HPA, dan generasi ingress. Ini melengkapi metrik node dan container standar.
- Metrik memakai label domain (workload, instance, volume, box, revisi, operation, worker) agar selaras dengan dashboard dan korelasi log.
- **Prometheus** men-scrape endpoint master, worker, agent, dan NGINX melalui discovery target dari API.

### Exporter worker dan discovery master

Endpoint worker aktif saat operator memberikan alamat listen. Contoh untuk
Prometheus di host yang sama:

```sh
kt worker run --metrics-listen 127.0.0.1:9108
```

Scrape `/metrics` untuk status agent, CPU yang tersedia untuk proses agent, dan
generasi volume lokal. Untuk scraper di host lain, gunakan jaringan privat
yang dibatasi atau proxy TLS karena listener worker ini tidak memiliki autentikasi.

Handler master menyediakan `/metrics` untuk status penjadwalan worker,
heartbeat, laporan disk, serta jumlah operasi dan move per fase. Handler
`/api/v1/metrics/targets` mengembalikan daftar alamat scrape yang dikonfigurasi
operator. Setelah handler dipasang pada API master, isi `http_sd_configs.url`
dengan alamat endpoint discovery tersebut. Handler master belum dipasang
pada server API yang berjalan. Observasi workload, instance, dan generasi
ingress menunggu integrasi sumber status.

Pemakaian resource container dibaca agent dari cgroup v2 tiap instance:
`kontiner_container_cpu_usage_seconds_total` (counter, `usage_usec` dari
`cpu.stat`; Prometheus menghitung rate) dan `kontiner_container_memory_bytes`
(`memory.current`), berlabel `worker`, `workload`, dan `instance`. Cgroup yang
hilang di tengah scrape dilewati tanpa menggagalkan scrape. Master mengekspos
status HPA: `kontiner_hpa_cpu_utilization_ratio`,
`kontiner_hpa_target_cpu_utilization_ratio`, `kontiner_hpa_replicas`
(`state=current|desired`), dan `kontiner_hpa_pending_replicas` (replika yang
tidak dapat ditempatkan). Daftar instance agent dan controller scaling di
master belum tersambung ke reconciler, jadi seri ini kosong sampai integrasi.

### HPA CPU

Mode `horizontal` hanya untuk workload stateless (tanpa volume) dengan minimum
satu replika. Utilisasi = total CPU terpakai / total CPU request pada replika
ready yang punya sampel lengkap (rate dari delta counter cgroup). Target replika
= pembulatan ke atas dari replika saat ini × utilisasi / target, dibatasi
min/max, dan tidak berubah di dalam toleransi (default 10%).

- Scale-up langsung, tetapi konservatif: replika tanpa sampel atau belum ready
  dihitung 0% sehingga sampel yang hilang tidak memicu scale-up.
- Scale-down ditunda selama rollout, bila ada replika belum ready atau sampel
  hilang, selama cooldown setelah perubahan terakhir (default 3 menit), dan
  memakai rekomendasi tertinggi dalam jendela stabilisasi (default 5 menit).
- Perubahan min/max diterapkan langsung.
- Replika yang diinginkan tetapi tidak dapat ditempatkan dilaporkan sebagai
  kapasitas tertunda.

### Rekomendasi vertikal dan resize

Mode `verticalRecommend` hanya menampilkan rekomendasi; tidak ada yang
diterapkan otomatis. Rekomendasi dihitung dari observasi cgroup semua replika
dalam jendela 7 hari (minimal 24 jam data dan 60 sampel, selain itu status
`wait`):

- Request CPU = persentil 90 pemakaian CPU + 15% (bukan rata-rata atau lonjakan
  sesaat), dibulatkan ke atas per 10m, minimum 10m.
- Request memori = puncak memori + 20%, dibulatkan ke MiB, minimum 16Mi.
- OOM kill di limit memori: puncak yang teramati terpotong limit, jadi request
  dinaikkan ke ≥ 1,2× limit lama dan limit ke 1,5× limit lama.
- Rata-rata periode ter-throttle > 10%: limit CPU dinaikkan 1,5×.
- Limit tidak pernah di bawah request. Perubahan request ≤ 10% tanpa perubahan
  limit dianggap `keep`.

Master mengekspos `kontiner_vertical_cpu_cores` dan
`kontiner_vertical_memory_bytes` (`bound=request|limit`,
`source=current|recommended`) serta `kontiner_vertical_resize_recommended`,
ditampilkan di dashboard Scaling dan HPA.

Operator menyetujui rekomendasi dengan apply revisi baru. Rencana resize
disimulasikan terhadap alokasi node **sebelum** ada instance yang dihentikan;
jika satu langkah saja tidak punya kapasitas, tidak ada yang dijalankan:

- Stateless: penggantian bergulir, satu instance tambahan berukuran baru per
  langkah, instance lama dihentikan setelah pengganti ready.
- Single-writer: hentikan lalu jalankan ulang di node yang sama bila muat
  (diutamakan). Bila tidak muat, atau node sedang cordon/drain, jalankan move
  volume ke node yang muat (termasuk ruang disk volume) lalu start di sana.
[Format metrik Prometheus](https://prometheus.io/docs/instrumenting/exposition_formats/) · [HTTP service discovery](https://prometheus.io/docs/prometheus/latest/http_sd/)

## Box Prometheus dan Grafana

Contoh [Box observability](../examples/observability/README.md) menyediakan image, manifest, volume, retensi Prometheus, serta provisioning datasource Grafana.

## Dashboard Grafana

Image Grafana pada [Box observability](../examples/observability/README.md)
mem-provision dashboard bawaan saat startup ke folder **Kontiner** (read-only,
dari image, bukan dari volume data), sehingga tetap tampil walau Grafana mulai
dari volume kosong. Semua dashboard memakai datasource ter-provision
`kontiner-prometheus` dan `kontiner-loki`.

| UID | Isi |
|---|---|
| `kontiner-cluster` | Agent aktif, worker dapat dijadwalkan dan yang cordon/drain/fenced, target scrape turun, umur heartbeat, disk bebas, CPU, kapasitas teralokasi |
| `kontiner-workloads` | Replika desired/running/ready, restart, probe gagal, log workload |
| `kontiner-volumes` | Move berjalan/gagal/berhasil, move per fase, generasi volume, pemakaian volume |
| `kontiner-ingress` | Service tanpa backend (503), ingress tertinggal generasi, 5xx, backend ready, generasi konfigurasi, request per status |
| `kontiner-scaling` | Utilisasi CPU terhadap target HPA, replika HPA, CPU dan memori container |
| `kontiner-control-plane` | Leader etcd, pergantian leader, ukuran DB, operasi aktif dan per fase, request API |
| `kontiner-logs` | Log historis Loki per workload |
| `kontiner-vault-demo` | Verifikasi env saat startup serta sinkronisasi Vault yang diterapkan atau tertunda untuk Box `vault-demo` |

Definisi dashboard ada di `internal/dashboards` (sumber tunggal). File JSON di
`examples/observability/dashboards/` dihasilkan darinya dengan
`go test ./internal/dashboards -update`. Tes menolak file yang tidak sinkron,
panel yang memakai metrik yang tidak diekspor dan tidak direncanakan, serta
metrik ekspor yang tidak tampil di dashboard mana pun.

Sebagian panel memakai metrik yang belum diekspor (dicatat di
`dashboards.Planned` beserta tiketnya, mis. KON-4.4 untuk workload, ingress,
dan API; KON-4.7 untuk cgroup dan HPA). Deskripsi panel tersebut otomatis
menyebut metrik dan tiket yang ditunggu, jadi "No data" di panel itu adalah
kondisi yang diharapkan, bukan kegagalan provisioning. Panel etcd memerlukan
scrape endpoint metrik etcd.

Untuk Grafana di luar Box, [Kontiner Logs](grafana/kontiner-logs.json) dapat
diimpor manual (pilih datasource Loki saat diminta). UID-nya sama dengan
dashboard ter-provision, jadi pakai salah satu, bukan keduanya.
[Impor dashboard Grafana](https://grafana.com/docs/grafana/latest/visualizations/dashboards/build-dashboards/import-dashboards/) · [Provisioning dashboard](https://grafana.com/docs/grafana/latest/administration/provisioning/#dashboards)

Setelah bootstrap, periksa folder **Kontiner**. Data tiap panel bergantung pada
metrik atau log yang sudah masuk ke datasource. Alerting dapat ditambahkan di
atas metrik Prometheus sesuai kebutuhan deployment.

Untuk melihat **Kontiner / Demo Vault**, jalankan
`MONITORING=1 VAULT_DEMO=1 scripts/setup-demo.sh up`. Buka folder
**Kontiner** di Grafana dan pilih rentang waktu yang mencakup startup demo.
Panel membaca riwayat Loki. Log sinkronisasi berhasil muncul saat Kontiner
menyimpan versi baru, sedangkan hasil pemeriksaan env muncul saat instance
dibuat. Untuk stack demo yang sudah berjalan, `up` membangun ulang `kt` dan
memperbarui dashboard dan operator dengan flag yang sama.
