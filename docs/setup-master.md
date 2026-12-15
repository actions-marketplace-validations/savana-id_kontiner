# Setup master

Master menjalankan control plane: API dan autentikasi, scheduler dan controller, serta etcd. Master memvalidasi manifest, menjadwalkan workload, merekonsiliasi state, dan menerbitkan konfigurasi rute ke NGINX.

Secara default, etcd berjalan di proses master dan menyimpan data di `<data-dir>/master/etcd`. Master juga bisa menggunakan cluster etcd eksternal melalui `--etcd-endpoints` dan flag TLS. Jika Vault dipakai, [plugin eksternal](../DESIGN.md#secret-vault-dan-inisialisasi-ala-incus) dipasang setelah API siap.

## Prasyarat

- Host Linux dengan systemd dan cgroup v2.
- Penyimpanan untuk etcd dengan backup terjadwal.
- Btrfs dan dependensi [worker](setup-worker.md#prasyarat) pada host master untuk worker sistem.
- Nama DNS/alamat stabil untuk endpoint API.

## Instal master

Perintah ini memasang rilis terbaru. Ganti `10.0.0.5` dengan alamat IPv4 host
master yang bisa dijangkau worker. Untuk versi tertentu, pakai
`https://github.com/savana-id/kontiner/releases/download/vX.Y.Z/install.sh`
dengan `--version vX.Y.Z`.

```sh
curl -fsSL --proto '=https' --proto-redir '=https' https://github.com/savana-id/kontiner/releases/latest/download/install.sh | sudo sh -s -- master --address 10.0.0.5
```

Installer memverifikasi binary dan unit systemd dari tag yang sama, menjalankan
preflight worker sistem, lalu menyalakan `kontiner-control-plane.target`. Master
menginisialisasi CA dan etcd di `/var/lib/kontiner-master`. Instalasi ini otomatis
menjalankan `master-worker-node` pada host master untuk monitoring, operator Vault,
dan Box sistem lainnya. Worker sistem menyimpan datanya di
`/var/lib/kontiner-system-worker` secara default. Jika Btrfs
dipasang di tempat lain, tambahkan `--worker-data-dir /mnt/btrfs/kontiner-system-worker`.
Tanpa disk atau partisi Btrfs terpisah, tambahkan `--btrfs-image 30G`: installer
membuat image Btrfs sparse di `DIR.img`, menambahkannya ke `/etc/fstab`, lalu
me-mount-nya di direktori data. Direktori itu harus kosong. Cocok untuk lab
dan host tunggal; untuk produksi, pakai disk Btrfs sungguhan.

Installer juga mencetak satu token enrollment serta fingerprint CA untuk
[worker node](setup-worker.md#instal-worker-node).
Context admin disimpan di `/etc/kontiner/admin-context.json`, dengan kredensial
di `/etc/kontiner/admin`. Bila installer dijalankan lewat `sudo`, user tersebut
juga mendapat salinan kredensial di `~/.kontiner/credentials/master` dan context
`master` di `~/.kontiner/config.json`. Periksa node dari host master:

```sh
kt get nodes
# sebagai root:
sudo env KONTINER_CONFIG=/etc/kontiner/admin-context.json /usr/local/bin/kt get nodes
```

## Jalankan master sebagai layanan systemd

Bagian ini menjelaskan pemasangan unit dari checkout dan migrasi dari proses manual.

Pasang `kt` di `/usr/local/bin/kt`, lalu jalankan dari root repositori. Unit memakai akun layanan `kontiner-master`. systemd menyiapkan direktori privat `/var/lib/kontiner-master` untuk state, dan `kt master serve` menginisialisasi CA serta etcd pada start pertama.

```sh
getent passwd kontiner-master >/dev/null || \
  sudo useradd --system --user-group --no-create-home --shell /usr/sbin/nologin kontiner-master
sudo install -m 0644 examples/systemd/kontiner-master.service \
  examples/systemd/kontiner-master-worker.service \
  examples/systemd/kontiner-control-plane.target /etc/systemd/system/
sudo install -d -m 0755 /etc/kontiner
```

Unit secara default mendengarkan di loopback. Agar worker di host lain dan operator di dalam Box bisa terhubung, tulis IP lokal yang akan dipakai master dan nama DNS atau IP yang dipakai klien ke `/etc/kontiner/master.env`. Ganti alamat contoh berikut sesuai host. `KONTINER_MASTER_ADVERTISE` adalah daftar nama untuk sertifikat TLS API, sedangkan `KONTINER_MASTER_LISTEN` menentukan alamat bind.

```ini
KONTINER_MASTER_LISTEN=10.0.0.5:9433
KONTINER_MASTER_ADVERTISE=kontiner.lab.example,10.0.0.5
```

Saat `kontiner-master` dimulai, systemd juga memulai `kontiner-master-worker`.
Service ini bergabung otomatis sebagai `master-worker-node` dengan CA lokal, tanpa token enrollment manual dan tanpa menyimpan kunci CA di direktori worker. Selanjutnya scheduler memesan worker tersebut untuk Box sistem, termasuk `monitoring` dan semua Box `plugin-*` seperti operator Vault. Workload aplikasi membutuhkan worker biasa.

Direktori worker sistem default adalah `/var/lib/kontiner-system-worker` dan harus berada di Btrfs. Jika master bind ke IP selain loopback atau direktori worker berada di mount lain, sesuaikan `/etc/kontiner/master-worker.env`, misalnya:

```ini
KONTINER_SYSTEM_WORKER_SERVER=https://10.0.0.5:9433
KONTINER_SYSTEM_WORKER_ADVERTISE=10.0.0.5
KONTINER_SYSTEM_WORKER_DATA_DIR=/mnt/btrfs/kontiner-system-worker
```

Gunakan URL yang sesuai dengan sertifikat master. Buat direktori Btrfs khusus terlebih dulu bila memakai mount lain, lalu tambahkan `RequiresMountsFor=` untuk direktori itu di bagian `[Unit]` melalui `systemctl edit kontiner-master-worker`. Jalankan satu agent worker pada host master agar pengelolaan bridge dan firewall tetap konsisten. Bila master memakai etcd eksternal, tambahkan flag endpoint dan TLS yang sama pada perintah `master join-system-worker` dalam drop-in unit worker sistem.

Jika master sudah punya data, hentikan proses sebelumnya sebelum menyalakan unit. Isi `KONTINER_MASTER_DATA_DIR` dengan nilai `--data-dir` lama. Pastikan akun layanan punya izin membaca dan menulis data itu, atau sesuaikan `User=` dan `Group=` lewat `sudo systemctl edit kontiner-master` agar memakai pemilik state sebelumnya. Pertahankan opsi koneksi etcd eksternal yang sudah digunakan, jika ada, lewat `ExecStart` pada drop-in yang sama.

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now kontiner-control-plane.target
sudo systemctl status kontiner-control-plane.target
sudo systemctl status kontiner-master
sudo systemctl status kontiner-master-worker
sudo journalctl -u kontiner-master -n 50 --no-pager
```

Gunakan `sudo systemctl restart kontiner-control-plane.target` untuk
merestart master dan worker sistem bersama, atau `sudo systemctl stop
kontiner-control-plane.target` untuk menghentikan keduanya. Worker node tetap
dikelola oleh `kontiner-worker.service` di host masing-masing. Jika hanya master
yang perlu direstart, gunakan `sudo systemctl restart kontiner-master`.

`kt master serve --systemd` memberi tahu systemd setelah API selesai
diinisialisasi dan port sudah terbuka. `kt worker run --systemd` memberi tahu
systemd setelah inisialisasi lokal selesai. Status node `Ready` tetap mengikuti
heartbeat yang ditampilkan `kt get nodes`. Kedua flag dipakai dalam unit
`Type=notify`; pemasangan unit dilakukan dengan langkah di atas.

Saat upgrade dari unit lama yang di-enable langsung, gunakan
`sudo systemctl disable kontiner-master.service` tanpa menghentikan prosesnya,
lalu enable target seperti di atas. Setelah mengganti binary, konfigurasi, atau
unit, restart komponen yang berubah. Jalankan `daemon-reload` jika unit atau
drop-in berubah. Restart memakai direktori data yang sama.

Controller Box berjalan di proses yang sama. `--controller-workers` (default 8) mengatur jumlah Box yang dapat direkonsiliasi paralel. `--reconcile-interval` (default 2s) mengatur pemeriksaan berkala rollout yang sedang berlangsung. API memakai TLS 1.3 dan sertifikat klien dari CA cluster untuk autentikasi di luar enrollment.

## Terbitkan identitas dan token worker

Installer sudah membuat satu identitas admin dan menerbitkan satu token join.
Jalankan perintah di bawah dari host master untuk membuat identitas operator
tambahan atau menerbitkan token baru. Sesuaikan `master_dir` dengan konfigurasi
unit. Contoh ini menyerahkan direktori kredensial operator kepada pengguna
terminal saat ini.

```sh
master_dir=/var/lib/kontiner-master
mkdir -p -m 0700 "$HOME/.kontiner"
sudo /usr/local/bin/kt master user create alice --role operator \
  --data-dir "$master_dir" --out "$HOME/.kontiner/alice"
sudo chown -R "$(id -u):$(id -g)" "$HOME/.kontiner/alice"
sudo -u kontiner-master /usr/local/bin/kt node token create --ttl 1h --data-dir "$master_dir"
```

Token bersifat sekali pakai untuk [setup worker](setup-worker.md). Untuk CI, buat identitas terpisah dengan `--role deployer --box NAMA`. Untuk Prometheus, gunakan `--role monitoring`. Masa berlaku default deployer adalah 30 hari dan peran lain 1 tahun. Gunakan `--valid-for` untuk mengubahnya.

## Verifikasi

```sh
kt context add lab --server https://kontiner.lab.example:9433 --credentials ~/.kontiner/alice
kt get nodes          # master-worker-node muncul sebagai Ready setelah heartbeat
```

Pada upgrade cluster, apply ulang Box sistem stateless untuk memindahkan placement ke worker sistem. Untuk Box sistem stateful seperti monitoring, pindahkan atau pulihkan volume ke worker sistem sebelum rollout. Scheduler mempertahankan batas placement saat worker sistem offline.

### Demo satu host

`SYSTEM_WORKER=1 scripts/setup-demo.sh up` otomatis menyiapkan master dan
`master-worker-node` tanpa memasang unit systemd. Demo baru dengan `MONITORING=1`
atau `VAULT_DEMO=1` memilih worker sistem jika addon aplikasi tidak ikut dipilih.
Demo gabungan pada satu host memakai worker bersama dengan `SYSTEM_WORKER=0`.

Skrip memakai kembali identitas di `WORKER_DIR` saat melanjutkan demo. Untuk
mencoba mode lain tanpa menghapus state lama, pilih `DEMO_DIR` dan `WORKER_DIR`
baru setelah menghentikan demo lama. Untuk tata letak dengan worker sistem dan
worker node yang terpisah, jalankan [worker node](setup-worker.md) di
host lain.

## Akses CLI dari luar jaringan (IP publik, tanpa DNS)

Secara default API hanya didengarkan di jaringan privat (`--listen`). Agar
operator atau CI di luar jaringan master bisa menjalankan `kt get nodes` dan
`kt apply`, aktifkan listener publik terpisah di IP publik statis master.
Listener ini mati sampai dikonfigurasi.

| | Listener privat (`--listen`) | Listener publik (`--public-listen`) |
|---|---|---|
| Sertifikat server | `pki/api.crt`, nama dari `--advertise` | `pki/api-public.crt`, hanya IP publik |
| Sertifikat klien | diminta (worker baru boleh enroll dengan token) | wajib saat handshake TLS 1.3 |
| Peran | semua | hanya `operator` dan `deployer` |
| Umur sertifikat klien | sampai 1 tahun | paling lama 720 jam (`--public-max-cert-lifetime`) |
| Rute | semua | `GET /nodes`, `POST /apply`, baca Box, baca/tunggu operasi |

Enrollment worker, penerbitan token dan sertifikat, rute worker, metrics,
secret, cordon/drain/fence, dan restore hanya ada di jaringan privat. etcd
tidak pernah didengarkan di jaringan (socket unix lokal). Setiap mutasi dan
setiap penolakan di listener publik tercatat di journal master
(`audit: public …`, berisi identitas, serial sertifikat, IP sumber, metode,
path, dan status; tanpa header, body, atau kredensial).

### 1. Firewall dan NAT

Buka port publik hanya untuk allowlist operator/CI. Contoh dengan nftables
(IP publik master `203.0.113.10`, port publik `9443`, operator dari
`198.51.100.0/24`):

```sh
nft add table inet kontiner
nft add chain inet kontiner input '{ type filter hook input priority 0; }'
nft add rule inet kontiner input tcp dport 9443 ip saddr 198.51.100.0/24 accept
nft add rule inet kontiner input tcp dport 9443 drop
```

Dengan ufw: `ufw allow from 198.51.100.0/24 to any port 9443 proto tcp` dan
pastikan tidak ada aturan `allow 9443` lain. Di cloud, pakai security group
dengan sumber yang sama. Jika master di belakang NAT, forward hanya port
publik (`9443`) ke master. Jangan forward port privat `9433`, port metrics,
atau port etcd. Port privat `9433` tetap hanya untuk jaringan worker. Port publik di
NAT boleh berbeda dari port listener (misalnya publik `8443` → master
`9443`); klien memakai port yang terlihat dari luar.

### 2. Aktifkan listener publik

Tambahkan ke `/etc/kontiner/master.env`, lalu restart master:

```sh
KONTINER_MASTER_EXTRA_ARGS=--public-listen :9443 --public-address 203.0.113.10
```

```sh
sudo systemctl restart kontiner-master.service
journalctl -u kontiner-master.service | grep 'public API listening'
```

`--public-address` harus IP (IPv4 atau IPv6), sama persis dengan alamat yang
dipakai klien: IP ini menjadi IP SAN sertifikat server publik. Jika IP publik
berubah, ubah nilai ini; sertifikat baru diterbitkan saat start. Master tidak
pernah mengikuti redirect atau memakai DNS untuk listener ini.

### 3. Identitas per operator, berumur pendek

Terbitkan di host master (jalur admin privat), satu identitas per orang atau
pipeline, dengan umur paling lama 720 jam:

```sh
sudo /usr/local/bin/kt master user create alice --role operator --valid-for 168h \
  --data-dir "$master_dir" --out /root/alice
```

Kirim `client.crt`, `client.key`, dan `ca.crt` ke operator lewat kanal
tepercaya (bukan email/chat terbuka). `ca.crt` adalah satu-satunya akar
kepercayaan klien: jangan ambil dari server yang belum diverifikasi. Di
mesin operator:

```sh
mkdir -p -m 0700 ~/.kontiner/remote
# salin client.crt, client.key, ca.crt ke ~/.kontiner/remote
chmod 600 ~/.kontiner/remote/client.key
kt context add remote --server https://203.0.113.10:9443 --credentials ~/.kontiner/remote --use
kt get nodes
kt apply -f box.yaml --wait
```

Klien menolak `http://`, menolak redirect, memverifikasi server hanya dengan
`ca.crt` dan IP di URL (tidak ada opsi skip-verify), dan menolak
`client.key` yang bisa dibaca grup/user lain.

### 4. Rotasi dan pencabutan

```sh
# ganti sertifikat alice: semua sertifikat lama dicabut, yang baru diterbitkan
sudo /usr/local/bin/kt master user rotate alice --role operator --valid-for 168h \
  --data-dir "$master_dir" --out /root/alice
# laptop hilang: cabut semua sertifikat alice yang sudah terbit
sudo /usr/local/bin/kt master user revoke alice --reason "laptop hilang" --data-dir "$master_dir"
# cabut satu sertifikat saja
sudo /usr/local/bin/kt master user revoke --cert /path/client.crt --data-dir "$master_dir"
sudo /usr/local/bin/kt master user revoked --data-dir "$master_dir"
```

Pencabutan berlaku di semua listener (privat dan publik) dalam ~2 detik, saat
master berjalan maupun tidak. Jika daftar pencabutan tidak bisa dibaca, API
menolak semua identitas (503) sampai bisa dibaca lagi. Catatan pencabutan
per-sertifikat dihapus otomatis setelah sertifikatnya kedaluwarsa. Rotasi
rutin: terbitkan ulang sebelum `--valid-for` habis, misalnya mingguan.

## Backup dan pemulihan

State control plane (node, operasi, revisi Box, assignment) tersimpan di etcd. Satu proses master dapat membuka direktori etcd embedded pada satu waktu. Gunakan direktori data dan akun layanan yang sesuai dengan unit.

- **Migrasi otomatis.** Master versi sebelumnya menyimpan state di `master/state.json`. Saat start pertama dengan versi ini, isi file itu dipindahkan ke etcd dengan epoch control plane yang sama, jadi worker tetap berjalan tanpa sinkron ulang. Setelah itu file diganti nama menjadi `state.json.moved-to-etcd`. Bila migrasi terputus, start berikutnya mengulanginya. Migrasi ditolak selama master versi lama masih berjalan pada direktori yang sama.
- **Akses etcd embedded.** etcd tidak membuka port TCP. Ia hanya mendengarkan pada socket Unix `master/etcd.sock` (mode 0600, di direktori 0700), sehingga hanya akun master dan root yang bisa terhubung. `kt master backup` memakai socket itu saat master berjalan. Log etcd ada di `master/etcd.log`.
- **Format backup** tetap sama (snapshot JSON dengan checksum). `kt master restore` hanya berjalan saat master berhenti, dan selalu menaikkan epoch. Untuk etcd eksternal, berikan flag `--etcd-*` yang sama ke `backup` dan `restore`, dan hentikan semua master sebelum restore.

```sh
sudo install -d -m 0700 -o kontiner-master -g kontiner-master /var/backups/kontiner-master
backup=/var/backups/kontiner-master/state-$(date +%F).json
sudo -u kontiner-master /usr/local/bin/kt master backup --data-dir /var/lib/kontiner-master \
  --out "$backup"
# Saat pemulihan, isi backup dengan path file yang ingin dipulihkan.
sudo systemctl stop kontiner-master
sudo -u kontiner-master /usr/local/bin/kt master restore --data-dir /var/lib/kontiner-master \
  --from "$backup"
sudo systemctl start kontiner-master
kt restore status      # tahanan setelah restore (lihat di bawah)
```

- Backup memverifikasi checksum dan ditulis dengan mode 0600.
- Restore memverifikasi checksum sebelum mengganti state.
- Restore selalu menaikkan epoch control plane di atas epoch snapshot maupun state yang diganti, sehingga assignment sebelum restore dapat dikenali sebagai usang.
- Worker menerima epoch control plane bersama daftar assignment dan mengirimnya kembali di setiap heartbeat dan laporan instance. Setelah restore, laporan dengan epoch lama ditolak (409 `stale_epoch`). Worker lalu mengambil ulang daftar assignment dalam putaran sync yang sama: instance yang di-assign setelah backup dihentikan, instance dari state hasil restore dijalankan, dan laporan berikutnya kembali diterima. Log worker mencatat `control plane restored (epoch A -> B)`.
- **Pemeriksaan agent.** Sebelum mengganti state, restore memeriksa setiap worker yang tercatat di backup (yang pernah berjalan dan tidak fenced): versinya harus kompatibel dengan master, dan agent-nya harus mendukung tahanan restore (fitur `restore-hold`, dilaporkan agent di heartbeat). Bila tidak, restore ditolak dengan daftar node-nya. Upgrade worker itu, atau hentikan dan fence, lalu ulangi; `--force` melewati pemeriksaan bila operator sudah memastikannya. Selama tahanan, master tidak mengirim assignment bervolume ke agent tanpa fitur itu.
- **Tahanan setelah restore.** State hasil restore bisa lebih tua dari cluster: volume yang dipindah setelah backup tercatat di node lama, instance yang dibuat setelah backup tidak dikenal. Karena itu restore memasang tahanan. Selama tahanan:
  - controller tidak menempatkan instance bervolume baru (alasan tampil di `kt describe box`);
  - worker tidak menjalankan instance bervolume yang belum berjalan di sana, dan tidak menghapus salinan volume apa pun (pembersihan move ditunda);
  - workload stateless berjalan seperti biasa.

  Setiap worker mengonfirmasi setelah selaras: tidak ada lagi instance yang tidak tercantum di state hasil restore yang masih berjalan atau memegang volume, dan worker melaporkan salinan volume yang ia pegang. Tahanan lepas otomatis bila semua node yang tidak fenced sudah mengonfirmasi dan salinannya cocok dengan state hasil restore. `kt restore status` menampilkan node yang ditunggu dan konflik, misalnya salinan volume di dua node, atau salinan di node selain pemilik yang tercatat. Selesaikan konflik (pertahankan salinan terbaru, hapus yang lain), fence node yang sudah hilang agar tidak ditunggu, atau lepaskan dengan `kt restore release --force` setelah memeriksanya.
- Simpan backup terpisah untuk CA (`master/pki`), token enrollment (`master/tokens.json`), dan kunci enkripsi Secret (`master/secrets.key`, bila ada).

Jadwalkan backup etcd, Vault, dan registry secara terpisah. Uji restore control plane secara terisolasi. Lihat bagian pemulihan di [DESIGN.md](../DESIGN.md).

## HA (opsional)

Untuk ketersediaan tinggi, gunakan tiga anggota etcd, controller dengan pemilihan leader, dan endpoint API stabil di depan beberapa master. Mulai dari satu master untuk MVP.
