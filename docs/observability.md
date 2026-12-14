# Observability

**Status** — Rancangan. Lihat [DESIGN.md](../DESIGN.md) untuk detail.

Kontiner menyatukan log dan metrik di Grafana. Prometheus, Grafana Loki, dan Grafana berjalan sebagai Box Kontiner (container OCI) dengan storage dan retensi mandiri pada volume Btrfs bernama sehingga dapat dipulihkan dari kondisi kosong.

## Log

- Agent menangkap stdout/stderr per instance dengan buffer lokal, batas ukuran, dan retensi.
- Log dikirim ke **Grafana Loki** dengan label workload, instance, worker, box, revisi, dan operation ID.
- `kontiner logs` membaca log live secara lokal dan log historis dari Loki. Log lokal tetap tersedia meski Loki tidak terjangkau.
- Nilai secret tidak boleh masuk ke log, event, manifest, atau backup.

```sh
kontiner logs notes               # live
kontiner logs notes --phase init  # fase init
kontiner logs notes --since 1h    # historis via Loki
```

## Metrik

- **Exporter Kontiner bawaan** pada master dan agent mengekspos metrik domain dalam format Prometheus: workload, instance, volume, move, operation, scheduler, HPA, dan generasi ingress. Ini melengkapi metrik node dan container standar.
- Metrik memakai label domain (workload, instance, volume, box, revisi, operation, worker) agar selaras dengan dashboard dan korelasi log.
- **Prometheus** men-scrape endpoint master, worker, agent, dan NGINX melalui discovery target dari API.

## Dashboard Grafana

Grafana membaca Prometheus (metrik) dan Loki (log) sebagai datasource. Dashboard bawaan di-provision saat startup untuk:

- Cluster dan node (kapasitas, tekanan disk, status drain).
- Workload dan instance (replika desired/running/ready, restart, probe gagal).
- Volume dan move (kemajuan dan hasil operasi).
- Service/Ingress dan NGINX (generasi rute, kode status, upstream sehat).
- Scaling dan HPA (penggunaan CPU terhadap request, replika target).
- Control plane (etcd dan API).

Verifikasi semua elemen penting tampil setelah bootstrap. Alerting dapat ditambahkan di atas metrik Prometheus sesuai kebutuhan deployment.
