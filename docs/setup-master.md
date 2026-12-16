# Setup master

Master menjalankan control plane: API dan autentikasi, scheduler dan controller, serta etcd. Master memvalidasi manifest, menjadwalkan workload, merekonsiliasi state, dan menerbitkan konfigurasi rute ke Traefik (`kt setup traefik`).

Secara default, etcd berjalan di proses master dan menyimpan data di `<data-dir>/master/etcd`. Master juga bisa menggunakan cluster etcd eksternal melalui `--etcd-endpoints` dan flag TLS. Jika Vault dipakai, [plugin eksternal](../DESIGN.md#secret-vault-dan-inisialisasi-ala-incus) dipasang setelah API siap.

## Prasyarat

- Host Linux amd64/arm64 dengan systemd dan cgroup v2.
- `runc`, `btrfs-progs`, `iproute2`, `nftables`, dan `util-linux` untuk worker sistem di host master ([prasyarat worker](setup-worker.md#prasyarat)).
- Penyimpanan untuk etcd dengan backup terjadwal.
- Alamat IPv4 privat (atau nama DNS) yang stabil untuk endpoint API.

## Instal master

Satu perintah, tanpa opsi wajib. Installer memasang rilis terbaru:

```sh
curl -fsSL --proto '=https' --proto-redir '=https' https://github.com/savana-id/kontiner/releases/latest/download/install.sh | sudo sh -s -- master
```

Installer menyiapkan master sampai siap pakai:

1. Mengunduh `kt` dan unit systemd dari tag yang sama, lalu memverifikasi SHA-256.
2. Memilih alamat master: IPv4 privat host (alamat sumber rute default, atau
   alamat privat pertama di luar bridge seperti `docker0` dan `kontiner0`).
3. Memastikan direktori data worker sistem ada di Btrfs. Bila belum, membuat
   image Btrfs sparse 30G di `/var/lib/kontiner-system-worker.img`, mencatatnya
   di `/etc/fstab`, dan me-mount-nya. Lalu menjalankan preflight.
4. Membuat akun `kontiner-master`, menulis `/etc/kontiner/master.env` dan
   `/etc/kontiner/master-worker.env`, lalu menyalakan
   `kontiner-control-plane.target` (master API di port 9433 dan
   `master-worker-node` untuk Box sistem seperti monitoring dan operator Vault).
5. Membuat user admin (`/etc/kontiner/admin`) dan context root
   (`/etc/kontiner/admin-context.json`). User yang menjalankan `sudo` mendapat
   salinan kredensial di `~/.kontiner/credentials/master` dan context `master`,
   sehingga `kt get nodes` langsung jalan tanpa `sudo`.
6. Mencetak ringkasan: alamat API, nama di sertifikat, **perintah siap salin untuk
   memasang worker node** (token sekali pakai 1 jam, fingerprint CA, dan versi
   master), serta cara memakai `kt` dari mesin lain.

### Opsi

Semua opsi boleh dikosongkan; isi hanya bila default tidak cocok.

| Opsi | Default | Fungsi |
| --- | --- | --- |
| `--address IPv4` | IPv4 privat host | Alamat yang dipakai worker dan klien. Master yang sudah terpasang mempertahankan alamatnya. |
| `--advertise NAMA,...` | (tidak ada) | Nama DNS atau IP tambahan di sertifikat API, misalnya `kontiner.lab.example`. Sertifikat diterbitkan ulang saat master restart. |
| `--worker-data-dir DIR` | `/var/lib/kontiner-system-worker` | Direktori data worker sistem, misalnya mount Btrfs sendiri. |
| `--btrfs-image SIZE` | `30G` | Ukuran image Btrfs bila direktori data belum di Btrfs (`512M`, `50G`, `1T`). |
| `--no-btrfs-image` | | Jangan buat image; gagal bila direktori data belum di Btrfs. |
| `--version vX.Y.Z` | rilis terbaru | Versi tertentu. Pakai installer dari tag yang sama: `releases/download/vX.Y.Z/install.sh`. |

Contoh dengan semua nilai ditentukan sendiri:

```sh
curl -fsSL --proto '=https' --proto-redir '=https' https://github.com/savana-id/kontiner/releases/download/vX.Y.Z/install.sh | \
  sudo sh -s -- master --address 10.0.0.5 --advertise kontiner.lab.example \
  --worker-data-dir /mnt/btrfs/kontiner-system-worker --no-btrfs-image --version vX.Y.Z
```

Image Btrfs cocok untuk lab dan host tunggal. Untuk produksi, pakai disk atau
partisi Btrfs sungguhan dan arahkan `--worker-data-dir` ke sana. Direktori yang
akan di-mount image harus kosong.

Menjalankan installer lagi aman: alamat, port, data, dan identitas yang sudah
ada dipakai kembali, binary dan unit diperbarui, lalu layanan direstart. Untuk
memasang dari source tanpa installer, lihat [Instal dari source](install-from-source.md).

### Kelola layanan

```sh
sudo systemctl restart kontiner-control-plane.target  # master dan worker sistem
sudo systemctl restart kontiner-master                # master saja
sudo systemctl stop kontiner-control-plane.target     # hentikan keduanya
sudo journalctl -u kontiner-master -u kontiner-master-worker -n 50 --no-pager
```

Konfigurasi ada di `/etc/kontiner/master.env` (`KONTINER_MASTER_LISTEN`,
`KONTINER_MASTER_ADVERTISE`, `KONTINER_MASTER_EXTRA_ARGS`) dan
`/etc/kontiner/master-worker.env`. Setelah mengubahnya, restart target.
Controller Box berjalan di proses master: `--controller-workers` (default 8)
mengatur jumlah Box yang direkonsiliasi paralel, dan `--reconcile-interval`
(default 2s) mengatur pemeriksaan rollout; tambahkan lewat
`KONTINER_MASTER_EXTRA_ARGS`. API memakai TLS 1.3 dan sertifikat klien dari CA
cluster.

Untuk mencopot master, lihat [Uninstall](../README.md#uninstall).

## Terbitkan identitas dan token worker

Installer sudah membuat satu identitas admin dan satu token join. Dari host
master, buat token baru untuk setiap worker berikutnya, atau identitas untuk
operator lain:

```sh
master_dir=/var/lib/kontiner-master
sudo -u kontiner-master kt node token create --ttl 1h --data-dir "$master_dir"
sudo kt master user create alice --role operator --data-dir "$master_dir" --out ./alice
sudo chown -R "$USER" ./alice
```

Token bersifat sekali pakai untuk [worker node](setup-worker.md). Salin
direktori `alice` ke mesin operator, lalu pasang CLI dengan
`install.sh --server https://ALAMAT:9433 --credentials ./alice`
([Instal CLI](../README.md#3-instal-cli)). Untuk CI, buat identitas terpisah
dengan `--role deployer --box NAMA`. Untuk Prometheus, gunakan `--role monitoring`.
Masa berlaku default deployer adalah 30 hari dan peran lain 1 tahun. Gunakan
`--valid-for` untuk mengubahnya.

## Verifikasi

```sh
kt get nodes          # master-worker-node muncul sebagai Ready setelah heartbeat
```

Scheduler memesan `master-worker-node` untuk Box sistem (`monitoring` dan Box
`plugin-*`). Workload aplikasi membutuhkan worker biasa. Pada upgrade cluster,
apply ulang Box sistem stateless untuk memindahkan placement ke worker sistem.
Untuk Box sistem stateful seperti monitoring, pindahkan atau pulihkan volume ke
worker sistem sebelum rollout. Scheduler mempertahankan batas placement saat
worker sistem offline.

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
