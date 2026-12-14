# Kontiner tasks

Referensi arsitektur: [DESIGN.md](DESIGN.md). Centang pekerjaan setelah kriteria penerimaannya terverifikasi. Kode tiket: `KON-<tiket>` untuk section dan `KON-<tiket>.<subtiket>` untuk item.

## KON-0 · Fondasi proyek

- [x] **KON-0.1** Simpan desain dan backlog MVP.
- [x] **KON-0.2** Buat repositori privat `savana-id/kontiner` dan push commit awal ke `main`.
- [x] **KON-0.3** Siapkan modul Go dan entry point CLI. Verifikasi build dan bantuan CLI.
- [ ] **KON-0.4** Tambahkan pemeriksaan format, vet, dan build di CI (token GitHub memerlukan scope `workflow`).
- [ ] **KON-0.5** Sediakan instalasi CLI Linux amd64/arm64 tanpa Go. Publikasikan binary bertag dan checksum SHA-256 sebagai aset GitHub Releases. Sediakan `install.sh` yang bisa diunduh tanpa token melalui curl dari GitHub Raw pada tag rilis, memilih arsitektur, memverifikasi checksum sebelum mengganti binary, dan memasang ke `~/.local/bin` secara default. Uji instalasi bersih tanpa login GitHub, upgrade, checksum salah, dan `kt version`.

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
- [ ] **KON-2.3** Sediakan join worker node: daftarkan worker ke master memakai token enrollment hingga tampil di `kt get nodes` dan menerima assignment.
- [ ] **KON-2.4** Implementasikan operasi asinkron, retry idempoten, dan pencatatan kemajuan.
- [ ] **KON-2.5** Pindahkan snapshot Btrfs antar-worker, commit kepemilikan atomik, dan verifikasi satu writer saat transfer terputus.
- [ ] **KON-2.6** Implementasikan cordon, drain, fencing, dan pemulihan backup volume serta etcd.
- [ ] **KON-2.7** Sediakan akses CLI jarak jauh ke API master melalui IP publik statis tanpa DNS. Gunakan `kt context add remote --server https://203.0.113.10:8443 --credentials ~/.kontiner/remote --use`, dengan IP contoh diganti IP master. Bergantung pada KON-2.2.
  - Listener HTTPS publik aktif hanya jika dikonfigurasi. Batasi port TCP 8443 di firewall atau security group ke IP/CIDR sumber operator yang diizinkan. Jika master di balik NAT, teruskan hanya port listener publik dan gunakan IP publik sebagai identitas sertifikat. Jaringan privat tetap melayani API internal, enrollment worker, dan metrik. etcd hanya dapat diakses melalui jaringan privat.
  - Wajibkan mTLS 1.3 sejak handshake. Sertifikat server dari CA cluster harus mencantumkan IP publik di IP SAN. CLI memverifikasi CA dan kecocokan IP, serta menolak HTTP, redirect, dan mode yang melewati verifikasi TLS. Bagikan `ca.crt` lewat kanal tepercaya.
  - Batasi rute publik ke `get nodes`, apply dan baca Box, serta baca dan tunggu operasi, sesuai peran. Penerbitan sertifikat dan token enrollment tetap melalui jalur admin privat. Terbitkan sertifikat klien berumur pendek per operator, simpan private key lokal dengan mode `0600`, sediakan rotasi dan pencabutan akses, serta audit mutasi dan penolakan tanpa merekam kredensial.
  - Kriteria penerimaan. Dari mesin di luar jaringan master, jalankan `kt get nodes` dan `kt apply -f box.yaml --wait` menggunakan IP publik dan sertifikat sah. Verifikasi firewall memblokir sumber di luar allowlist, serta API menolak akses tanpa sertifikat, sertifikat salah, kedaluwarsa atau dicabut, CA atau IP SAN salah, peran tanpa izin, dan permintaan ke rute internal. Dokumentasikan konfigurasi firewall/NAT, setup context, dan rotasi sertifikat di `docs/setup-master.md`.

## KON-3 · Service, Vault, dan init

- [ ] **KON-3.1** Jalankan Vault sebagai container, render secret ke tmpfs, dan jalankan bootstrap native dari profil dan override workload.
- [ ] **KON-3.2** Implementasikan Service privat, DNS, NGINX Ingress/TLS (ingress berjalan sebagai container, sertifikat dari Vault), dan pengakuan konfigurasi saat drain.
- [ ] **KON-3.3** Tambahkan NoCloud opsional untuk image sistem yang kompatibel.
- [ ] **KON-3.4** Beri setiap instance IP internal otomatis: worker membuat bridge lokal dan veth per instance, lalu mengalokasikan IP dari subnet privat cluster tanpa bentrok (master membagi blok subnet per worker) dan melepasnya saat instance berhenti. Secara default IP ini hanya bisa diakses dari instance dalam Box yang sama (lintas worker, lewat rute antar-worker di jaringan privat): instance dari Box lain, host, jaringan luar, dan cluster lain ditolak oleh firewall. Tampilkan IP di `kt get inst` dan `kt describe box`, serta sediakan nama DNS internal per workload (`WORKLOAD` atau `WORKLOAD.BOX`) yang hanya dapat di-resolve dari dalam Box yang sama agar aplikasi tidak bergantung pada IP yang berubah saat instance diganti.
- [ ] **KON-3.5** Tambahkan Service mode NodePort untuk akses dari luar cluster (host lokal, LAN): `type: NodePort` membuka port dari rentang tetap (default 30000–32767, bisa ditetapkan dengan `nodePort` atau dialokasikan otomatis tanpa bentrok antar-Service) di IP worker, lalu meneruskannya ke endpoint ready Service. Port tetap sama saat instance diganti. Tampilkan alamat `IP-worker:nodePort` di `kt get svc` dan `kt describe box`. Port ditutup saat Service atau Box dihapus. Kriteria penerimaan: pada demo satu mesin, `redis-cli -h 127.0.0.1 -p <nodePort> ping` dari host menjawab `PONG`, sedangkan IP internal Redis tidak bisa diakses dari host maupun dari instance Box lain, tetapi bisa diakses dari instance lain di Box yang sama.

## KON-4 · Observability, scaling, dan kesiapan operasional

- [ ] **KON-4.1** Kumpulkan stdout/stderr per instance dengan buffer lokal, batas ukuran, dan retensi; pastikan `kt logs` tetap tersedia meski backend agregasi mati.
- [ ] **KON-4.2** Jalankan Grafana Loki sebagai Box Kontiner (container, storage dan retensi mandiri, dapat dipulihkan dari kosong) dan kirim log dari agent worker dengan label workload, instance, worker, box, revisi, dan operation ID.
- [x] **KON-4.3** Sambungkan `kt logs` ke Loki untuk query historis, sediakan dashboard Grafana, dan dokumentasikan retensi, kebijakan agar nilai secret tidak masuk log, serta perilaku saat Loki tidak tersedia.
- [ ] **KON-4.4** Bangun exporter Kontiner bawaan yang mengekspos metrik domain (workload, instance, volume, move, operation, scheduler, HPA, generasi ingress) dalam format Prometheus pada master dan agent dengan label standar, di samping metrik node/container; sediakan discovery target dari API.
- [ ] **KON-4.5** Jalankan Prometheus dan Grafana sebagai Box Kontiner (container, retensi mandiri, dapat dipulihkan dari kosong), dengan Grafana membaca metrik Prometheus dan log Loki sebagai datasource.
- [ ] **KON-4.6** Provision dashboard Grafana bawaan saat startup untuk cluster/node, workload/instance, volume dan move, Service/Ingress dan NGINX, scaling/HPA, serta control plane (etcd/API); verifikasi semua elemen penting tampil.
- [ ] **KON-4.7** Kumpulkan metrik cgroup dan terapkan HPA CPU untuk stateless.
- [ ] **KON-4.8** Tampilkan rekomendasi vertikal dan terapkan resize melalui penggantian instance atau move.
- [ ] **KON-4.9** Uji load balancing, pemulihan, tekanan disk, dan hilangnya control plane.
- [ ] **KON-4.10** Dokumentasikan deployment lab, rotasi sertifikat, dan upgrade worker bertahap.
- [ ] **KON-4.11** Sediakan `kt setup-monitoring` yang memasang stack Grafana bawaan dalam satu perintah: Loki, Prometheus, dan Grafana sebagai Box (volume dibuat otomatis saat apply, image publik atau bawaan tanpa build manual, datasource dan dashboard Kontiner ter-provision), plus log collector di semua worker yang otomatis mengirim stdout/stderr setiap instance ke Loki tanpa `kt worker ship-logs` manual. Perintah idempoten (aman diulang, juga untuk upgrade), mencetak URL dan cara login Grafana, dan setelah selesai `kt logs WORKLOAD` langsung bekerja tanpa `--loki-url`. Bergantung pada jaringan instance (KON-3.4: IP internal; KON-3.5: NodePort; KON-3.2: DNS Service) agar Grafana, Loki, dan Prometheus saling terjangkau dan Grafana dapat dibuka dari luar; saat ini setiap container punya network namespace tanpa antarmuka keluar. Kriteria penerimaan: pada demo satu mesin (`scripts/setup-demo.sh`), `kt setup-monitoring` lalu `kt apply -f scripts/samples/redis.yaml --wait`, log Redis tampil di `kt logs redis` dan di Grafana, dan panel dashboard terisi.
- [x] **KON-4.12** Tanpa Loki, `kt logs WORKLOAD` membaca log terbaru langsung dari worker melalui master (bukan hanya `--local-dir` dengan sudo di worker), dengan otorisasi per peran.

## KON-5 · GitHub Action untuk deploy

- [ ] **KON-5.1** Bangun GitHub Action `kontiner-deploy` yang menjalankan `kt apply -f <box>.yaml --wait` dengan context, server, dan kredensial dari secret, lalu meneruskan ID operasi serta status box ke output step dan ringkasan job.
- [ ] **KON-5.2** Kemas action (metadata `action.yml`, composite atau container image bertag, dan rilis bertag `v1`) dengan input path manifest, context, dan timeout, serta uji di workflow contoh yang men-deploy sebuah Box.
- [ ] **KON-5.3** Publikasikan action ke GitHub Marketplace dengan README penggunaan, ikon/kategori, dan contoh workflow deploy Box end-to-end.

## KON-6 · SDK Go

- [ ] **KON-6.1** Sediakan package Go publik untuk API Kontiner yang dapat diimpor dari modul lain. MVP mencakup apply dan get untuk Box/workload, list node, serta get dan wait operasi. Dukung konfigurasi alamat API, TLS dan kredensial sesuai kontrak API, `context.Context`, error API bertipe, dan idempotency key yang konsisten saat retry mutasi. Dokumentasikan versi API yang didukung dan contoh apply lalu wait. Verifikasi dengan tes client dan satu uji integrasi terhadap API versi yang didukung. Bergantung pada KON-2.2 dan KON-2.4.

## Hasil validasi 14 Desember 2026

- **KON-0.1–0.3, KON-1.1.** Desain dan backlog ada di riwayat `main`. Repositori `savana-id/kontiner` kini publik. Build, bantuan CLI, dan preflight lulus. Preflight memberi peringatan Btrfs karena direktori data default belum dibuat pada host uji.
- **KON-4.3.** Uji lokal dengan Loki dan Grafana dalam kontainer terisolasi mengonfirmasi query historis `kt logs` dengan filter instance, dashboard log yang diprovision dengan datasource Loki, serta pembacaan log lokal melalui `--local-dir` setelah Loki dihentikan. Retensi dan kebijakan secret tercantum di [panduan observability](docs/observability.md).

| Tiket terbuka | Bukti yang masih kurang atau pengujian yang gagal |
| --- | --- |
| KON-0.4–0.5 | Workflow dan installer ada; uji installer lokal lulus. GitHub belum memiliki run Actions atau rilis publik untuk menguji instalasi dari GitHub Raw pada amd64 dan arm64. |
| KON-1.2–1.3, KON-1.5–1.7 | Uji smoke runc nyata di data dir Btrfs lulus 14 Desember 2026 (`TestRuncSmoke`, `TestStandaloneSmoke`, `TestRegistrySmoke`, `TestLifecycleSmoke`): workload tanpa master, registry bootstrap dengan push/pull terpisah, isolasi dan limit, volume tetap ada setelah instance diganti, readiness, exit status, log, dan cleanup setelah kegagalan maupun restart agent. Diajukan DONE di need-review.md. |
| KON-1.4 | Pull dari registry HTTPS berdasarkan digest, impor offline, dan siklus rootfs lulus pada tes paket dan uji smoke runc nyata (diulang 14 Desember 2026 setelah perbaikan). Pull bersamaan untuk digest yang sama memakai staging masing-masing dan commit atomik, sehingga pull yang gagal tidak menghapus cache pull lain. Diajukan DONE di need-review.md. |
| KON-2.1–2.3 | API mTLS dan join teruji dengan state berbasis file. Bootstrap dan backend etcd belum tersedia. Join belum menangani nama node yang valid tetapi membuat nama file pending melebihi batas filesystem, dan join bersamaan pada data dir yang sama belum diserialisasi. |
| KON-2.4 | Tes yang ada mencakup operasi asinkron, progress, dan retry biasa. Balapan retry dengan request lain yang memakai key sama untuk Box berbeda (ID operasi yang kemudian hilang) sudah diperbaiki dan diuji deterministik; menunggu review. Reservasi multi-target untuk move dan fase Aborting/Aborted ada di KON-2.5. |
| KON-2.5 | Tahap 1 selesai dan diuji: rekonsiliasi move terputus, penempatan dan mount hanya pada pemilik dan generasi terkini, reservasi workload + semua volume dengan pemulihan reservasi parsial, serta abort sebelum commit (Aborting/Aborted). Belum: replikasi Btrfs nyata antar-host, commit multi-volume dalam satu transaksi, API/CLI move, rekonsiliasi dari agent, dan uji dua worker. |
| KON-2.6–2.7 | Restore etcd nyata belum terbukti. Akses CLI lewat listener publik terpisah, pembatasan rute, pencabutan sertifikat, dan firewall belum lulus uji dari luar jaringan master. |
| KON-3.1–3.3 | Komponen secret, Service/Ingress, dan seed NoCloud punya tes paket. Integrasi Vault, reload NGINX dan drain, serta boot image cloud-init masih perlu diverifikasi. |
| KON-4.11 | `kt setup-monitoring`, field `files:` workload, pengiriman log otomatis dari agent, dan identitas monitoring tersedia dan teruji di tingkat paket dan CLI. Kriteria penerimaan di demo nyata (image ditarik, Grafana terbuka, log Redis tampil di Grafana, panel terisi) belum dijalankan. |
| KON-4.1–4.2, KON-4.4–4.6 | Fallback log dan query Loki terverifikasi. Capture dan ship otomatis dari workload runc, deployment dan pemulihan Box observability, serta pengisian panel utama dari scrape Prometheus terhadap worker, master, dan etcd masih perlu dibuktikan. |
| KON-4.7–4.10 | Algoritma scaling dan skenario offline teruji. Integrasi scaling dengan workload nyata, uji kegagalan di lab, serta verifikasi langkah deployment, rotasi sertifikat, dan upgrade bertahap masih terbuka. |
| KON-5.1–5.3 | Uji composite lokal terhadap master lab lulus untuk deploy, gagal, timeout, dan keluaran action. Workflow di runner GitHub, rilis action `v1`, dan publikasi Marketplace belum terverifikasi. |
| KON-6.1 | SDK Go publik `github.com/savana-id/kontiner/sdk` tersedia (hanya library standar), dengan uji client, uji integrasi terhadap API v1 nyata, dan uji impor dari modul lain; menunggu review. CLI masih memakai `internal/client`. |
