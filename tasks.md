# Kontiner tasks

Referensi arsitektur: [DESIGN.md](DESIGN.md). Centang pekerjaan setelah kriteria penerimaannya terverifikasi. Kode tiket: `KON-<tiket>` untuk section dan `KON-<tiket>.<subtiket>` untuk item.

## KON-0 · Fondasi proyek

- [x] **KON-0.1** Simpan desain dan backlog MVP.
- [x] **KON-0.2** Buat repositori privat `savana-id/kontiner` dan push commit awal ke `main`.
- [x] **KON-0.3** Siapkan modul Go dan entry point CLI. Verifikasi build dan bantuan CLI.
- [ ] **KON-0.4** Tambahkan pemeriksaan format, vet, dan build di CI (token GitHub memerlukan scope `workflow`).

## KON-1 · Runtime satu worker

- [x] **KON-1.1** Buat preflight Linux untuk systemd, cgroup v2, runc, Btrfs, dan jaringan.
- [ ] **KON-1.2** Sediakan provisioning worker: pasang dependensi (runc, Btrfs, systemd), jalankan preflight, dan start agent untuk menjalankan workload secara standalone (tanpa master).
- [ ] **KON-1.3** Jalankan registry privat sebagai container OCI dengan hak push CI dan hak pull worker; sediakan image cache lokal untuk bootstrap dependensi fondasi tanpa registry.
- [ ] **KON-1.4** Tarik image OCI berdasarkan digest dan siapkan rootfs yang dapat dibuang.
- [ ] **KON-1.5** Jalankan proses dengan namespace, pembatas resource, dan konfigurasi keamanan default.
- [ ] **KON-1.6** Buat volume bernama, mount ke workload, dan pertahankan data saat restart membuat instance baru.
- [ ] **KON-1.7** Laporkan readiness, exit status, event, dan log. Uji cleanup setelah agent atau proses gagal.

## KON-2 · Master, worker, dan pemindahan volume

- [ ] **KON-2.1** Sediakan bootstrap master: pasang binary agent, jalankan etcd dan API/controller sebagai container bootstrap dari image cache lokal pada volume Btrfs, inisialisasi CA, serta terbitkan token enrollment pertama.
- [ ] **KON-2.2** Implementasikan API, etcd, enrollment mTLS, assignment bergenerasi, dan scheduler.
- [ ] **KON-2.3** Sediakan join worker node: daftarkan worker ke master memakai token enrollment hingga tampil di `kontiner get nodes` dan menerima assignment.
- [ ] **KON-2.4** Implementasikan operasi asinkron, retry idempoten, dan pencatatan kemajuan.
- [ ] **KON-2.5** Pindahkan snapshot Btrfs antar-worker, commit kepemilikan atomik, dan verifikasi satu writer saat transfer terputus.
- [ ] **KON-2.6** Implementasikan cordon, drain, fencing, dan pemulihan backup volume serta etcd.

## KON-3 · Service, Vault, dan init

- [ ] **KON-3.1** Jalankan Vault sebagai container, render secret ke tmpfs, dan jalankan bootstrap native dari profil dan override workload.
- [ ] **KON-3.2** Implementasikan Service privat, DNS, NGINX Ingress/TLS (ingress berjalan sebagai container, sertifikat dari Vault), dan pengakuan konfigurasi saat drain.
- [ ] **KON-3.3** Tambahkan NoCloud opsional untuk image sistem yang kompatibel.

## KON-4 · Observability, scaling, dan kesiapan operasional

- [ ] **KON-4.1** Kumpulkan stdout/stderr per instance dengan buffer lokal, batas ukuran, dan retensi; pastikan `kontiner logs` tetap tersedia meski backend agregasi mati.
- [ ] **KON-4.2** Jalankan Grafana Loki sebagai Box Kontiner (container, storage dan retensi mandiri, dapat dipulihkan dari kosong) dan kirim log dari agent worker dengan label workload, instance, worker, box, revisi, dan operation ID.
- [ ] **KON-4.3** Sambungkan `kontiner logs` ke Loki untuk query historis, sediakan dashboard Grafana, dan dokumentasikan retensi, kebijakan agar nilai secret tidak masuk log, serta perilaku saat Loki tidak tersedia.
- [ ] **KON-4.4** Bangun exporter Kontiner bawaan yang mengekspos metrik domain (workload, instance, volume, move, operation, scheduler, HPA, generasi ingress) dalam format Prometheus pada master dan agent dengan label standar, di samping metrik node/container; sediakan discovery target dari API.
- [ ] **KON-4.5** Jalankan Prometheus dan Grafana sebagai Box Kontiner (container, retensi mandiri, dapat dipulihkan dari kosong), dengan Grafana membaca metrik Prometheus dan log Loki sebagai datasource.
- [ ] **KON-4.6** Provision dashboard Grafana bawaan saat startup untuk cluster/node, workload/instance, volume dan move, Service/Ingress dan NGINX, scaling/HPA, serta control plane (etcd/API); verifikasi semua elemen penting tampil.
- [ ] **KON-4.7** Kumpulkan metrik cgroup dan terapkan HPA CPU untuk stateless.
- [ ] **KON-4.8** Tampilkan rekomendasi vertikal dan terapkan resize melalui penggantian instance atau move.
- [ ] **KON-4.9** Uji load balancing, pemulihan, tekanan disk, dan hilangnya control plane.
- [ ] **KON-4.10** Dokumentasikan deployment lab, rotasi sertifikat, dan upgrade worker bertahap.

## KON-5 · GitHub Action untuk deploy

- [ ] **KON-5.1** Bangun GitHub Action `kontiner-deploy` yang menjalankan `kontiner apply -f <box>.yaml --wait` dengan context, server, dan kredensial dari secret, lalu meneruskan ID operasi serta status box ke output step dan ringkasan job.
- [ ] **KON-5.2** Kemas action (metadata `action.yml`, composite atau container image bertag, dan rilis bertag `v1`) dengan input path manifest, context, dan timeout, serta uji di workflow contoh yang men-deploy sebuah Box.
- [ ] **KON-5.3** Publikasikan action ke GitHub Marketplace dengan README penggunaan, ikon/kategori, dan contoh workflow deploy Box end-to-end.

## KON-6 · SDK Go

- [ ] **KON-6.1** Sediakan package Go publik untuk API Kontiner yang dapat diimpor dari modul lain. MVP mencakup apply dan get untuk Box/workload, list node, serta get dan wait operasi. Dukung konfigurasi alamat API, TLS dan kredensial sesuai kontrak API, `context.Context`, error API bertipe, dan idempotency key yang konsisten saat retry mutasi. Dokumentasikan versi API yang didukung dan contoh apply lalu wait. Verifikasi dengan tes client dan satu uji integrasi terhadap API versi yang didukung. Bergantung pada KON-2.2 dan KON-2.4.
