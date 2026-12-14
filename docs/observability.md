# Observability

**Status** — Rancangan. Lihat [DESIGN.md](../DESIGN.md) untuk detail.

Kontiner menyatukan log dan metrik di Grafana. Prometheus, Grafana Loki, dan Grafana berjalan sebagai Box Kontiner (container OCI) dengan storage dan retensi mandiri pada volume Btrfs bernama sehingga dapat dipulihkan dari kondisi kosong.

## Log

- Agent menangkap stdout/stderr per instance dengan buffer lokal, batas ukuran, dan retensi.
- Log dikirim ke **Grafana Loki** dengan label indeks `workload`, `worker`, dan `box`. Field `instance`, `revision`, dan `operation` memakai structured metadata. Konfigurasikan Loki dengan indeks TSDB, skema v13 atau lebih baru, dan `allow_structured_metadata: true`. [Dokumentasi structured metadata](https://grafana.com/docs/loki/latest/get-started/labels/structured-metadata/)
- `kontiner logs WORKLOAD` membaca riwayat dari Loki. Default-nya satu jam terakhir dan maksimal 100 record, ditampilkan dari lama ke baru. Set `KONTINER_LOKI_URL` atau pakai `--loki-url`. [API query Loki](https://grafana.com/docs/loki/latest/reference/loki-http-api/#query-logs-within-a-range-of-time)

```sh
export KONTINER_LOKI_URL=https://loki.example.internal
kontiner logs notes --since 1h --limit 100
kontiner logs notes --instance inst-018 --since 20m
```

### Saat Loki tidak tersedia

Query historis melaporkan kegagalan dan keluar dengan kode nonzero. Untuk membaca
log yang masih tersimpan, jalankan perintah ini di worker pemilik log dengan
direktori instance yang sesuai:

```sh
kontiner logs --local-dir /var/lib/kontiner/logs/inst-018 --since 1h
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
kontiner worker ship-logs --log-dir /var/lib/kontiner/logs/inst-018 \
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
kontiner worker run --metrics-listen 127.0.0.1:9108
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

Verifikasi setelah bootstrap: folder Kontiner berisi ketujuh dashboard, dan
setiap panel yang tidak ditandai "Belum ada data" menampilkan data. Alerting
dapat ditambahkan di atas metrik Prometheus sesuai kebutuhan deployment.
