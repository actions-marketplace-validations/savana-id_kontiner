# Uji kegagalan di lab (KON-4.9)

Empat skenario di bawah mengikuti tabel kegagalan di [DESIGN.md](../DESIGN.md).
Logika tiap skenario diuji tanpa host di `internal/scenario` (`go test
./internal/scenario`). Uji lab di bawah tetap wajib sebelum KON-4.9 dianggap
selesai, karena membuktikan perilaku yang hanya terlihat pada runc, NGINX,
etcd, dan jaringan nyata.

## Prasyarat

- Satu master dan tiga worker Btrfs (`w1`, `w2`, `w3`) yang sudah join, satu
  worker ingress, serta Box observability (Prometheus, Loki, Grafana).
- Workload stateless `web` dengan 4 replika, readiness `/ready`, Service dan
  Ingress `notes.lab.example`.
- Workload stateful `db` dengan volume `db-data`.
- Generator beban HTTP dari luar cluster, misalnya
  `hey -z 10m -c 50 https://notes.lab.example/`.
- Catat setiap langkah: waktu, perintah, ID operasi, dan hasil. Simpan log
  generator beban untuk melihat error dan latency.

## 1. Load balancing

1. Jalankan beban 10 menit. Di Grafana (dashboard Service, Ingress, dan
   NGINX), pastikan request tersebar ke keempat backend dan tidak ada 5xx.
2. `kontiner get instances web`: replika tersebar, tidak lebih dari 2 per
   worker.
3. Buat satu replika gagal readiness, misalnya dengan endpoint debug aplikasi
   atau dengan memblokir port. Dalam satu siklus probe, backend itu keluar dari
   upstream (`nginx -T` di worker ingress) dan error klien tidak bertambah
   setelah keluar.
4. Hentikan semua replika: Ingress menjawab 503, bukan timeout.

**Lulus jika** tidak ada request ke backend yang tidak ready setelah satu
siklus probe, dan 503 muncul saat tidak ada backend.

## 2. Worker hilang dan pemulihan

1. Saat beban berjalan, putuskan jaringan `w2` (`ip link set <if> down` atau
   blokir di firewall). Jangan matikan dayanya.
2. Setelah batas heartbeat, `kontiner get nodes` menunjukkan `w2` fenced.
   Replika `web` di `w2` diganti di worker lain dan rute `w2` ditarik dari
   NGINX.
3. Selama partisi, pastikan instance di `w2` tetap hidup secara lokal, tetapi
   agent `w2` ditolak saat memanggil API dengan token lama.
4. Pulihkan jaringan. `w2` tidak menerima placement sampai bukti stop
   diberikan (`stop`, `power`, atau `storage`) dan operator menjalankan
   uncordon.
5. Ulangi dengan worker yang memegang `db-data`: volume tidak boleh di-mount
   writable di worker lain sebelum bukti stop mencakup volume itu.

**Lulus jika** error klien hanya terjadi selama jendela deteksi, tidak ada dua
writer `db-data`, dan `w2` kembali dalam keadaan cordon.

## 3. Tekanan disk

1. Di `w1`, isi filesystem data sampai di bawah ambang (bawaan: maksimum dari
   5 GiB atau 5% kapasitas), misalnya dengan
   `fallocate -l <ukuran> /var/lib/kontiner/fill`.
2. `kontiner get nodes` dan panel "Worker tekanan disk" menunjukkan tekanan
   pada `w1`. Scale `web` naik: replika baru tidak ditempatkan di `w1`. Move
   volume ke `w1` ditolak dengan alasan tekanan disk.
3. Pastikan image cache yang tidak dirujuk instance mana pun dan log instance
   yang sudah dihapus dibersihkan. Volume aktif, image instance yang berjalan,
   dan backup dalam retensi tetap ada.
4. Hapus file pengisi. Tekanan hilang setelah ruang kosong melewati ambang
   ditambah margin 10%, lalu `w1` menerima placement lagi.

**Lulus jika** tidak ada placement atau staging baru di `w1` selama tekanan,
dan tidak ada data aktif yang terhapus.

## 4. Control plane hilang

1. Saat beban berjalan, hentikan container API master dan etcd.
2. Instance tetap melayani dan NGINX tetap memakai rute terakhir. Error klien
   tidak bertambah. `kontiner apply` gagal dengan jelas, tidak menggantung.
3. Selama master mati, matikan satu replika `web`. NGINX menandainya gagal
   lewat deteksi pasif dan beban pindah ke replika lain.
4. Pulihkan etcd dari snapshot terakhir ke volume baru (lihat
   [setup master](setup-master.md)), lalu jalankan ulang API.
5. Node, workload, cordon, dan kepemilikan volume kembali sesuai snapshot.
   Epoch control plane naik, laporan worker untuk generasi lama ditolak, dan
   assignment kembali konsisten tanpa replika ganda.

**Lulus jika** trafik ke backend sehat tidak terputus selama master mati, dan
state setelah restore konsisten.

## Hasil

Tuliskan hasil tiap skenario (lulus atau gagal, bukti, ID operasi, tautan
panel Grafana) di `need-review.md` pada entri KON-4.9.
