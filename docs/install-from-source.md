# Instal dari source (manual)

Panduan ini memasang Kontiner langkah demi langkah dari checkout repositori,
tanpa `install.sh`. Hasilnya sama dengan installer: master dan worker sistem
lewat `kontiner-control-plane.target`, worker node lewat
`kontiner-worker.service`, dan CLI dengan context siap pakai. Pakai panduan ini
untuk membangun dari commit tertentu, mengaudit setiap langkah, atau host tanpa
akses ke GitHub Releases. Untuk jalur cepat, lihat [Quick start](../README.md#quick-start).

Contoh di bawah memakai:

| Nilai | Contoh |
| --- | --- |
| IPv4 privat master | `10.0.0.5` |
| Port API | `9433` |
| Data master | `/var/lib/kontiner-master` |
| Data worker sistem (master) | `/var/lib/kontiner-system-worker` |
| Data worker node | `/var/lib/kontiner` |

## 1. Siapkan host (semua host)

Kontiner butuh Linux amd64/arm64 dengan systemd dan cgroup v2. Pasang
dependensi runtime. Contoh untuk Debian/Ubuntu:

```sh
sudo apt-get update
sudo apt-get install -y git make runc btrfs-progs iproute2 nftables util-linux
```

Aktifkan IPv4 forwarding untuk jaringan instance:

```sh
echo 'net.ipv4.ip_forward=1' | sudo tee /etc/sysctl.d/99-kontiner.conf
sudo sysctl --system
```

Untuk build, pasang [Go 1.26 atau lebih baru](https://go.dev/dl/) dan GNU Make di
mesin build. Mesin build boleh berbeda dari host tujuan; cukup salin binary
`kt` hasil build.

## 2. Build `kt`

```sh
git clone https://github.com/savana-id/kontiner.git
cd kontiner
git checkout vX.Y.Z          # opsional: tag atau commit tertentu
make build                   # menghasilkan bin/kt (statis, CGO_ENABLED=0)
sudo install -m 0755 bin/kt /usr/local/bin/kt
kt version
```

Unit systemd mengharapkan binary di `/usr/local/bin/kt`. Pakai binary dari
commit yang sama di master dan semua worker; worker tidak boleh lebih baru dari
master. Untuk build silang, jalankan `GOARCH=arm64 make build`.

## 3. Siapkan direktori data Btrfs (master dan worker)

Volume Kontiner adalah subvolume Btrfs, jadi direktori data worker harus di
Btrfs. Di master, direktorinya `/var/lib/kontiner-system-worker`; di worker
node, `/var/lib/kontiner`. Ganti `DIR` di bawah sesuai host.

**Pilihan A, disk atau partisi Btrfs (produksi).** Periksa nama perangkat dengan
`lsblk -f` sebelum memformat. `mkfs.btrfs` menghapus isi perangkat.

```sh
DIR=/var/lib/kontiner
sudo mkfs.btrfs /dev/sdb1
sudo mkdir -p "$DIR"
echo "UUID=$(sudo blkid -s UUID -o value /dev/sdb1) $DIR btrfs defaults 0 0" | sudo tee -a /etc/fstab
sudo mount "$DIR"
```

**Pilihan B, image file (lab, host tunggal).** Sama dengan yang dibuat
installer: file sparse yang di-mount lewat loop device.

```sh
DIR=/var/lib/kontiner
sudo mkdir -p "$DIR"                      # harus kosong
sudo truncate -s 30G "$DIR.img"
sudo chmod 0600 "$DIR.img"
sudo mkfs.btrfs -q "$DIR.img"
echo "$DIR.img $DIR btrfs loop,nofail 0 0" | sudo tee -a /etc/fstab
sudo systemctl daemon-reload
sudo mount "$DIR"
```

Periksa hasilnya, lalu jalankan preflight:

```sh
findmnt "$DIR"                                 # FSTYPE harus btrfs
sudo kt worker preflight --data-dir "$DIR"     # semua baris harus PASS
```

## 4. Master

### 4.1 Akun layanan dan unit

```sh
getent passwd kontiner-master >/dev/null || \
  sudo useradd --system --user-group --no-create-home --shell /usr/sbin/nologin kontiner-master
sudo install -m 0644 examples/systemd/kontiner-master.service \
  examples/systemd/kontiner-master-worker.service \
  examples/systemd/kontiner-control-plane.target /etc/systemd/system/
sudo install -d -m 0755 /etc/kontiner
```

systemd menyiapkan `/var/lib/kontiner-master` (milik `kontiner-master`, 0700),
dan `kt master serve` menginisialisasi CA serta etcd pada start pertama.

### 4.2 Konfigurasi

Unit secara default hanya mendengarkan di loopback. Tulis alamat yang dipakai
worker dan klien. `KONTINER_MASTER_LISTEN` adalah alamat bind, dan
`KONTINER_MASTER_ADVERTISE` adalah daftar nama/IP di sertifikat API (tambahkan
nama DNS bila ada):

```sh
sudo tee /etc/kontiner/master.env >/dev/null <<'EOF'
KONTINER_MASTER_LISTEN=10.0.0.5:9433
KONTINER_MASTER_ADVERTISE=10.0.0.5,kontiner.lab.example
EOF
sudo tee /etc/kontiner/master-worker.env >/dev/null <<'EOF'
KONTINER_SYSTEM_WORKER_DATA_DIR=/var/lib/kontiner-system-worker
KONTINER_SYSTEM_WORKER_SERVER=https://10.0.0.5:9433
KONTINER_SYSTEM_WORKER_ADVERTISE=10.0.0.5
EOF
```

Bila data worker sistem ada di direktori lain, ganti
`KONTINER_SYSTEM_WORKER_DATA_DIR` dan tambahkan dependensi mount:

```sh
sudo mkdir -p /etc/systemd/system/kontiner-master-worker.service.d
printf '[Unit]\nRequiresMountsFor=\nRequiresMountsFor=%s\n' /mnt/btrfs/kontiner-system-worker | \
  sudo tee /etc/systemd/system/kontiner-master-worker.service.d/20-kontiner-data-dir.conf
```

Opsi master lain, seperti listener publik, etcd eksternal, atau
`--controller-workers`, masuk ke `KONTINER_MASTER_EXTRA_ARGS` di `master.env`.

### 4.3 Jalankan

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now kontiner-control-plane.target
systemctl status kontiner-master kontiner-master-worker --no-pager
sudo journalctl -u kontiner-master -u kontiner-master-worker -n 50 --no-pager
```

`kontiner-master-worker` bergabung otomatis sebagai `master-worker-node` dengan
CA lokal, tanpa token. Scheduler memesan node itu untuk Box sistem.

### 4.4 Kredensial dan context admin

Buat identitas operator untuk user Anda, lalu tambahkan context:

```sh
sudo kt master user create admin --role operator \
  --data-dir /var/lib/kontiner-master --out ~/.kontiner/credentials/master
sudo chown -R "$USER" ~/.kontiner
chmod 0700 ~/.kontiner ~/.kontiner/credentials ~/.kontiner/credentials/master
kt context add master --server https://10.0.0.5:9433 \
  --credentials ~/.kontiner/credentials/master --use
kt get nodes          # master-worker-node: Ready
```

### 4.5 Token untuk worker node

```sh
sudo -u kontiner-master kt node token create --ttl 1h --data-dir /var/lib/kontiner-master
```

Keluarannya memuat token sekali pakai dan fingerprint CA (`sha256:...`). Buat
satu token untuk setiap worker.

## 5. Worker node

Di setiap host worker, selesaikan langkah 1 sampai 3 (dependensi, binary `kt`
versi master, dan `/var/lib/kontiner` di Btrfs dengan preflight lulus).

### 5.1 Join

```sh
sudo env KONTINER_JOIN_TOKEN=TOKEN kt node join \
  --data-dir /var/lib/kontiner \
  --server https://10.0.0.5:9433 \
  --ca-sha256 sha256:CA_FINGERPRINT \
  --name worker-a
```

Worker membuat kunci privatnya sendiri dan hanya mengirim CSR. Identitas
disimpan di `/var/lib/kontiner/pki/current` dan alamat master di
`/var/lib/kontiner/cluster.json`. `--name` opsional (default hostname). Aturan
lengkapnya ada di [Detail enrollment](setup-worker.md#detail-enrollment).

### 5.2 Unit dan konfigurasi

```sh
sudo install -m 0644 examples/systemd/kontiner-worker.service /etc/systemd/system/
sudo install -d -m 0755 /etc/kontiner
sudo tee /etc/kontiner/worker.env >/dev/null <<'EOF'
KONTINER_WORKER_DATA_DIR=/var/lib/kontiner
EOF
sudo systemctl daemon-reload
sudo systemctl enable --now kontiner-worker
sudo journalctl -u kontiner-worker -n 50 --no-pager
```

Variabel opsional di `worker.env`: `KONTINER_WORKER_ADVERTISE` (default IP lokal
yang dipakai ke master) dan `KONTINER_WORKER_METRICS_LISTEN` (misalnya
`10.0.0.12:9108`). Untuk direktori data lain, ganti `KONTINER_WORKER_DATA_DIR`
dan tambahkan drop-in `RequiresMountsFor=` seperti di langkah 4.2, untuk
`kontiner-worker.service`.

### 5.3 Verifikasi

Dari master:

```sh
kt get nodes          # worker-a: Ready setelah heartbeat pertama
```

## 6. CLI di mesin lain

Build atau salin `kt` ke mesin operator (tidak perlu root), lalu ambil
kredensial dari master:

```sh
# di master
sudo kt master user create alice --role operator --data-dir /var/lib/kontiner-master --out ./alice
sudo chown -R "$USER" ./alice
# di mesin operator, setelah menyalin ./alice
install -D -m 0755 bin/kt ~/.local/bin/kt
kt context add master --server https://10.0.0.5:9433 --credentials ./alice --use
kt get nodes
```

`kt context add` menyimpan path absolut direktori kredensial, jadi letakkan
direktori itu di tempat permanen (misalnya `~/.kontiner/credentials/master`)
sebelum menambah context.

## 7. Upgrade dari source

Upgrade master dulu, lalu worker satu per satu ([upgrade bertahap](upgrade.md)):

```sh
git pull && git checkout vX.Y.Z
make build
sudo install -m 0755 bin/kt /usr/local/bin/kt
sudo systemctl restart kontiner-control-plane.target   # di master
sudo systemctl restart kontiner-worker                 # di setiap worker, setelah kt node drain
```

Bila unit di `examples/systemd/` berubah, salin ulang dan jalankan
`sudo systemctl daemon-reload` sebelum restart.

## 8. Mencopot

Dari checkout yang sama, `sudo sh uninstall.sh` menghentikan layanan dan
menghapus unit serta binary; `--purge` juga menghapus data. Lihat
[Uninstall](../README.md#uninstall).
