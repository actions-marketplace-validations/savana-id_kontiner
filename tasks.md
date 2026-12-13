# Kontiner tasks

Referensi arsitektur: [DESIGN.md](DESIGN.md). Centang pekerjaan setelah kriteria penerimaannya terverifikasi.

## 0. Fondasi proyek

- [x] Simpan desain dan backlog MVP.
- [x] Buat repositori privat `savana-id/kontiner` dan push commit awal ke `main`.
- [x] Siapkan modul Go dan entry point CLI. Verifikasi build dan bantuan CLI.
- [ ] Tambahkan pemeriksaan format, vet, dan build di CI (token GitHub memerlukan scope `workflow`).

## 1. Runtime satu worker

- [ ] Buat preflight Linux untuk systemd, cgroup v2, runc, Btrfs, dan jaringan.
- [ ] Tarik image OCI berdasarkan digest dan siapkan rootfs yang dapat dibuang.
- [ ] Jalankan proses dengan namespace, pembatas resource, dan konfigurasi keamanan default.
- [ ] Buat volume bernama, mount ke workload, dan pertahankan data saat restart membuat instance baru.
- [ ] Laporkan readiness, exit status, event, dan log. Uji cleanup setelah agent atau proses gagal.

## 2. Master, worker, dan pemindahan volume

- [ ] Implementasikan API, etcd, enrollment mTLS, assignment bergenerasi, dan scheduler.
- [ ] Implementasikan operasi asinkron, retry idempoten, dan pencatatan kemajuan.
- [ ] Pindahkan snapshot Btrfs antar-worker, commit kepemilikan atomik, dan verifikasi satu writer saat transfer terputus.
- [ ] Implementasikan cordon, drain, fencing, dan pemulihan backup volume serta etcd.

## 3. Service, Vault, dan init

- [ ] Implementasikan Service privat, DNS, NGINX Ingress/TLS, dan pengakuan konfigurasi saat drain.
- [ ] Siapkan registry privat dengan hak push CI dan hak pull worker.
- [ ] Render secret Vault ke tmpfs dan jalankan bootstrap native dari profil dan override workload.
- [ ] Tambahkan NoCloud opsional untuk image sistem yang kompatibel.

## 4. Scaling dan kesiapan operasional

- [ ] Kumpulkan metrik cgroup dan terapkan HPA CPU untuk stateless.
- [ ] Tampilkan rekomendasi vertikal dan terapkan resize melalui penggantian instance atau move.
- [ ] Uji load balancing, pemulihan, tekanan disk, dan hilangnya control plane.
- [ ] Dokumentasikan deployment lab, rotasi sertifikat, dan upgrade worker bertahap.
