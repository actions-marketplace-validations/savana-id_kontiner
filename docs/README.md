# Panduan Operator Kontiner

**Status** — Dokumentasi untuk arsitektur yang diusulkan. Perintah, manifest, dan alur di bawah adalah rancangan dan belum diimplementasikan. Lihat kemajuan di [tasks.md](../tasks.md).

Panduan ini menjelaskan cara menyiapkan dan mengoperasikan cluster Kontiner kecil. Untuk latar belakang arsitektur lengkap, baca [DESIGN.md](../DESIGN.md).

## Daftar isi

1. [Konsep](concepts.md) — model objek: Box, Workload, Revision, Instance, Volume, Service, Ingress, Operation.
2. [Setup master](setup-master.md) — bootstrap control plane dan penerbitan token enrollment.
3. [Setup worker node](setup-worker.md) — provisioning host dan join ke cluster.
4. [Deploy sebuah Box](deploy-box.md) — menulis manifest, apply, rollback, dan delete.
5. [Jaringan dan Service](networking.md) — Service privat, DNS, NGINX Ingress, dan TLS via Vault.
6. [Observability](observability.md) — log (Loki), metrik (Prometheus), dan dashboard Grafana bawaan.

## Topologi target MVP

Satu master (API, scheduler, etcd), dua worker Linux (agent, runc, Btrfs), satu NGINX ingress, dan layanan infrastruktur: Vault, registry OCI privat, penyimpanan backup, serta stack observability (Prometheus, Loki, Grafana). Cluster diasumsikan saling dipercaya, memakai Btrfs lokal dan HTTP(S).

**Semua dependensi dijalankan sebagai container OCI, bukan paket pada host.** Dependensi fondasi (etcd, API, registry, Vault) dimulai sebagai container bootstrap dari image cache lokal sebelum control plane tersedia; sisanya (Prometheus, Loki, Grafana, NGINX) dideploy sebagai Box Kontiner. Masing-masing menyimpan state pada volume Btrfs bernama dengan startup mandiri.
