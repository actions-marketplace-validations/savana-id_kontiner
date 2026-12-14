# Upgrade bertahap

**Status** — Aturan kompatibilitas versi sudah diterapkan saat enrollment dan
saat agent tersambung ulang (`internal/version`, `internal/master`).
Perintah node (`cordon`, `drain`, `uncordon`) dan pemeriksaan kapasitas
mengikuti rancangan dan menunggu API master.

## Aturan versi

`kontiner version` ✅ menampilkan versi binary. Master dan worker:

- harus satu versi **major**;
- worker boleh tertinggal **paling banyak satu versi minor** dari master;
- worker **tidak boleh lebih baru** dari master;
- versi patch bebas.

Contoh untuk master 1.4.x: worker 1.3.x dan 1.4.x diterima, sedangkan 1.2.x,
1.5.x, dan 2.x ditolak. Konsekuensinya, master selalu di-upgrade lebih dulu,
dan cluster tidak boleh melompati lebih dari satu versi minor sekaligus.

Master menolak enrollment worker yang tidak kompatibel. Worker yang
tersambung ulang dengan versi tidak kompatibel, misalnya karena di-upgrade
melewati master, dicatat versinya dan langsung di-cordon agar tidak menerima
assignment baru.

## Urutan

1. **Backup.** Ambil snapshot etcd dan uji restore di lingkungan terpisah
   sebelum upgrade control plane.
2. **Master.** Upgrade master, lalu verifikasi API sehat dan
   `kontiner get nodes` menampilkan semua worker. Worker yang tertinggal satu
   versi minor tetap berjalan.
3. **Worker, satu node setiap kali.** Ulangi untuk tiap worker.

## Upgrade satu worker

1. **Cek kapasitas pengganti.** Pastikan worker lain dapat menampung replika
   stateless dari node ini, termasuk ruang disk. Jika tidak cukup, tambah
   kapasitas dulu. Jangan memulai drain yang tidak bisa diselesaikan.
2. **Cordon:** `kontiner node cordon w1`. Tidak ada placement baru, dan
   instance yang berjalan tetap hidup.
3. **Drain:** `kontiner node drain w1`. Replika stateless diganti di node
   lain (pengganti ready dulu, baru yang lama berhenti). Volume stateful
   ditampilkan dan dipindahkan dengan `kontiner move` atau dibiarkan bila
   downtime singkat dapat diterima.
4. **Upgrade binary** dan restart agent. Agent melaporkan versinya saat
   tersambung ulang. Jika ditolak, perbaiki versinya dan jangan uncordon.
5. **Verifikasi:** `kontiner version` di host, `kontiner describe node w1`,
   preflight lulus, dan metrik `kontiner_agent_up` bernilai 1 di dashboard
   cluster.
6. **Uncordon:** `kontiner node uncordon w1`. Tunggu workload stabil
   (dashboard Workload dan instance, tanpa probe gagal) sebelum lanjut ke
   worker berikutnya.

## Rollback

Jika worker bermasalah setelah upgrade, biarkan tetap cordon, pasang kembali
binary versi sebelumnya (masih kompatibel karena tertinggal satu minor), lalu
ulangi verifikasi. Rollback master ke versi minor sebelumnya diperbolehkan
selama tidak ada worker yang sudah di-upgrade melewatinya. Jika ada, worker
itu akan ditolak dan di-cordon sampai diturunkan juga.
