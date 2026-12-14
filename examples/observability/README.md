# Box observability

Contoh ini menyiapkan Prometheus dan Grafana sebagai satu Box dengan dua volume
Btrfs bernama. Loki disediakan oleh Box terpisah. Manifest mengikuti
[rancangan Box](../../docs/deploy-box.md). Deployment melalui `kontiner apply`
menunggu API dan rekonsiliasi Box.

## Build dan konfigurasi

Dari direktori ini, build kedua image. Ganti `registry.lab.example` dengan
registry privat yang dapat diakses worker. Untuk rilis, gunakan
`--build-arg BASE_IMAGE=repository@sha256:...` untuk mematok digest image dasar,
lalu catat digest hasil build untuk deployment.

```sh
docker build -f Containerfile.prometheus -t registry.lab.example/observability/prometheus:1 .
docker build -f Containerfile.grafana -t registry.lab.example/observability/grafana:1 .
docker push registry.lab.example/observability/prometheus:1
docker push registry.lab.example/observability/grafana:1
```

- Buat `prometheus-data` dan `grafana-data` sebagai dua volume independen dengan
  akses tulis untuk UID/GID masing-masing image. Kontiner memasangnya ke
  `/prometheus` dan `/var/lib/grafana`.
- Simpan admin awal Grafana di Vault dengan referensi `kv/observability/grafana`.
  Renderer harus menghasilkan file `/run/secrets/grafana/admin_password` yang
  dapat dibaca UID Grafana. Password awal hanya digunakan ketika database
  Grafana dibuat. Untuk volume lama, gunakan mekanisme rotasi Grafana.
- Provisioning memberi Grafana datasource `kontiner-prometheus` dan
  `kontiner-loki`, dengan Prometheus sebagai default. URL memakai DNS Service
  privat. Jika alamat lab berbeda, override `KONTINER_PROMETHEUS_URL` dan
  `KONTINER_LOKI_URL` di lingkungan Grafana.
- Konfigurasi Prometheus memulai scrape terhadap dirinya sendiri. Aktifkan
  blok `http_sd_configs` di `prometheus.yml` setelah API master melayani
  discovery. Siapkan file CA dan sertifikat client sebagai secret runtime
  sesuai policy deployment, dan sesuaikan skema serta kredensial scrape dalam
  jaringan privat. Rebuild image dengan konfigurasi lab. Endpoint Prometheus
  dan Grafana pada contoh hanya diakses melalui Service privat.

- Base `grafana/grafana:*-slim` tidak membawa plugin datasource Prometheus dan
  Loki dan akan mengunduhnya dari grafana.com setiap start ke volume data.
  `Containerfile.grafana` memasang keduanya saat build ke
  `/usr/share/grafana/plugins-kontiner` (di image, bukan volume) dan mematikan
  instalasi runtime (`GF_PLUGINS_PREINSTALL_DISABLED=true`), jadi Grafana bisa
  boot dari volume kosong tanpa akses internet. Build tetap membutuhkan akses ke
  grafana.com; untuk rilis, patok versi dengan
  `--build-arg PROMETHEUS_PLUGIN_VERSION=... --build-arg LOKI_PLUGIN_VERSION=...`.
- Image Grafana juga mem-provision dashboard bawaan Kontiner (`dashboards.yml`
  dan `dashboards/`) ke folder Kontiner. File JSON dihasilkan dari
  `internal/dashboards`; setelah mengubah definisi, jalankan
  `go test ./internal/dashboards -update` sebelum build. Lihat
  [dashboard Grafana](../../docs/observability.md#dashboard-grafana).

Cek sintaks scrape sebelum push:

```sh
docker run --rm --entrypoint /bin/promtool \
  registry.lab.example/observability/prometheus:1 \
  check config /etc/prometheus/prometheus.yml
```

## Retensi dan pemulihan

Prometheus menyimpan TSDB selama 15 hari atau sampai batas ukuran retensi
5 GB terpicu. Sisakan ruang tambahan untuk WAL dan compaction. Retensi Grafana
dan Loki terpisah. Volume Grafana menyimpan SQLite dan state Grafana, sedangkan
sampel metrik dan log tetap mengikuti retensi datasource masing-masing.
[Retensi penyimpanan Prometheus](https://prometheus.io/docs/prometheus/latest/storage/) · [Provisioning Grafana](https://grafana.com/docs/grafana/latest/administration/provisioning/)

Untuk mulai dari kosong, siapkan dua volume baru, secret admin, dan DNS Service.
Setelah kedua workload ready, cek query `up{job="prometheus"}` melalui Grafana
dan cari satu log yang telah dikirim ke Loki. Untuk uji restart, buat ulang
instance dengan volume lama dan ulangi query untuk timestamp sebelum restart.
Pastikan state Grafana masih ada. Untuk pemulihan dari backup, hentikan writer
sebelum mengambil snapshot yang konsisten, pulihkan ke volume baru, verifikasi
data, lalu pasang volume hasil restore. Mulai dengan volume kosong akan
menginisialisasi penyimpanan baru dan provisioning datasource dari image.
