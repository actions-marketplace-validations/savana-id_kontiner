# Setup worker node

**Status**
- ✅ `worker preflight`, `node join`, `worker run` mode terhubung (heartbeat, menerima assignment, melapor status instance, fencing), dan mode standalone (Box dari `<data-dir>/boxes`).
- ✅ Eksekutor container (runc): tarik image berdasarkan digest, rootfs sementara, volume bernama, user namespace, readiness, log, stop bertahap, dan pembersihan setelah agent restart. Uji smoke runc/Btrfs nyata belum dijalankan (lihat di bawah).
- Belum: pemasangan Secret Kontiner dan profil init. Workload yang memakainya dilaporkan `Failed` dengan alasan yang jelas. Sinkronisasi dari Vault direncanakan melalui plugin terpisah.
- ✅ `kt node cordon|uncordon|drain|fence|unfence` (lihat [Operasi node](#operasi-node)).
- Belum: `describe node`, `label`, dan pemindahan volume lewat API/CLI (KON-2.5).

Worker menjalankan runtime: menarik image, menyiapkan rootfs, mengatur namespace dan cgroup, memasang volume, menjalankan init, dan melaporkan status ke master. Peran NGINX ingress dapat digabung dengan worker node pada cluster awal.

## Prasyarat

- Host Linux dengan systemd dan cgroup v2 dengan subtree terdelegasi.
- `runc` dan tooling OCI.
- Btrfs untuk subvolume volume dan snapshot.
- Rentang UID/GID yang konsisten antar-worker agar volume dapat dipindah.
- Konektivitas ke API master dan registry.

## Instal worker node

Worker tidak boleh lebih baru dari master. Bila rilis baru terbit setelah
master dipasang, pasang worker dengan versi master: unduh installer dari
`https://github.com/savana-id/kontiner/releases/download/vX.Y.Z/install.sh`
dan tambahkan `--version vX.Y.Z` (lihat `kt version` di master). Ganti alamat API, fingerprint CA,
dan nama worker sesuai host. Ambil fingerprint dan token dari output installer
master atau dari [penerbitan token baru](setup-master.md#terbitkan-identitas-dan-token-worker).
Token berlaku untuk satu join. Tempel token saat installer memintanya.

```sh
curl -fsSL --proto '=https' --proto-redir '=https' https://github.com/savana-id/kontiner/releases/latest/download/install.sh | sudo sh -s -- worker --server https://10.0.0.5:9433 --ca-sha256 sha256:CA_FINGERPRINT --name worker-a
```

Installer menjalankan preflight, melakukan enrollment lewat TLS dengan CA yang
dipin, lalu mengaktifkan
`kontiner-worker.service`. Direktori data default adalah `/var/lib/kontiner`.
Pakai `--worker-data-dir /mnt/btrfs/kontiner-worker` untuk mount Btrfs lain.
Tanpa disk atau partisi Btrfs terpisah, tambahkan `--btrfs-image 30G`: installer
membuat image Btrfs sparse di `DIR.img`, menambahkannya ke `/etc/fstab`, lalu
me-mount-nya di direktori data. Direktori itu harus kosong. Cocok untuk lab
dan host tunggal; untuk produksi, pakai disk Btrfs sungguhan.
Untuk eksekusi tanpa terminal, teruskan `KONTINER_JOIN_TOKEN` ke proses
installer, misalnya dengan `sudo --preserve-env=KONTINER_JOIN_TOKEN sh -s -- worker ...`
setelah variabel di-export. Token dipakai saat join dan tidak disimpan di unit.

Menjalankan installer lagi pada direktori yang sudah join akan memakai identitas
dan URL master yang tersimpan, lalu merestart service. Dari host dengan context
operator, verifikasi `kt get nodes` setelah heartbeat pertama.

## Setup manual

## 1. Provisioning host

Pasang dependensi, lalu jalankan preflight untuk memverifikasi systemd, cgroup v2, runc, Btrfs, dan jaringan.

```sh
sudo kt worker preflight --data-dir /var/lib/kontiner
```

Perbaiki setiap temuan sebelum melanjutkan. Installer berhenti sebelum join jika preflight gagal.

### Mode standalone (tanpa master)

Worker yang belum join (atau dijalankan dengan `--standalone`) menjalankan Box dari berkas manifest lokal:

```sh
sudo mkdir -p /var/lib/kontiner/boxes
sudo cp hello.yaml /var/lib/kontiner/boxes/
sudo kt worker run          # --boxes DIR untuk direktori lain
```

- **Desired state.** Setiap `*.yaml`/`*.yml` di `<data-dir>/boxes` adalah satu Box. Menambah, mengubah, atau menghapus berkas berlaku dalam 2 detik.
- **Replika.** Setiap workload dijaga pada jumlah replikanya. Mengubah `replicas` saja tidak mengganti instance yang berjalan.
- **Perubahan spec.** Instance lama dihentikan dulu, lalu instance baru dimulai (tidak ada surge di mode standalone; aman untuk volume single-writer).
- **Gagal.** Instance yang keluar atau gagal start diganti dengan ID baru, dengan backoff 1s, 2s, 4s, … hingga 1 menit. Backoff kembali ke awal setelah instance ready. Pengganti workload bervolume menunggu volume dilepas.
- **Berkas tidak valid.** Kesalahan dicatat di log dan versi valid terakhir tetap berjalan. Box dengan nama yang sama di dua berkas: berkas kedua diabaikan.
- **Dihapus.** Workload dihentikan, lalu dilupakan setelah volume dilepas.
- **Batasan.** Service dan Ingress butuh master dan diabaikan. Image ditarik berdasarkan tag lewat registry (lihat kredensial pull di bawah). Agent yang di-restart membersihkan container lama, lalu menjalankan instance baru.

## 2. Join ke cluster

Di master, terbitkan token. Keluarannya memuat fingerprint CA cluster dan perintah join yang siap disalin:

```sh
kt node token create --ttl 1h
```

Jika master dijalankan sebagai layanan systemd, gunakan perintah penerbitan token dengan akun dan direktori data master dari [panduan master](setup-master.md#terbitkan-identitas-dan-token-worker).

Di worker, jalankan join sebagai root. Pada contoh ini direktori volume Btrfs dipasang di `/var/lib/kontiner`.

```sh
sudo kt node join \
  --data-dir /var/lib/kontiner \
  --server https://kontiner.lab.example:9433 \
  --token "$TOKEN_ENROLLMENT" \
  --ca-sha256 "$CA_FINGERPRINT" \
  --name worker-a \
  --label zone=lab
```

- **Kepercayaan ke master.** Worker hanya memercayai master lewat CA yang di-pin: `--ca-sha256` (fingerprint dari `node token create`) atau `--ca-file` (salinan `ca.crt`). Salah satunya wajib. Ambil fingerprint atau file CA dari kanal operator tepercaya, bukan dari server yang akan di-join. Bila server tidak menunjukkan CA itu, join ditolak sebelum token terkirim.
- **Identitas endpoint.** Sertifikat server wajib berlaku untuk nama atau IP di `--server` (pada kedua mode, termasuk saat master dialamatkan lewat IP). Sertifikat dari CA yang benar tetapi untuk endpoint lain ditolak sebelum token terkirim.
- **Bentuk `--server`.** Hanya `https://host[:port]`, tanpa user, path, query, atau fragment. Redirect tidak pernah diikuti, baik saat join maupun di mode terhubung.
- **Nama node.** Huruf kecil, angka, `-`, dan `.` (RFC 1123, maksimal 253 karakter). Default: hostname dalam huruf kecil. Nama yang tidak valid ditolak di worker dan di master.
- **Kunci privat.** Worker membuat kuncinya sendiri dan hanya mengirim CSR. Kunci tidak pernah meninggalkan worker.
- **Pemeriksaan sertifikat.** Sertifikat yang diterima diperiksa: CA-nya sama, perannya worker, namanya node ini, dan cocok dengan kunci.
- **File yang disimpan.** Identitas di `<data-dir>/pki/current`, alamat master di `<data-dir>/cluster.json` (0600). Join kedua ditolak.
- **Kapasitas.** Default seluruh CPU dan `MemTotal` dikurangi 512Mi. Ubah dengan `--cpu` dan `--memory`.
- **Join terputus.** Bila koneksi putus atau respons hilang, jalankan ulang perintah `node join` yang sama dengan token yang sama.
  - Kunci yang disimpan sebelum percobaan pertama (`pki/pending-<sha256 nama node>.key`, 0600; nama file memakai digest karena nama node bisa 253 byte) dipakai lagi, dan master menandatangani ulang untuk token, nama node, dan kunci yang sama.
  - Hal ini hanya berlaku sampai token kedaluwarsa dan sebelum node pertama kali melapor.
  - Hanya satu `node join` per data dir pada satu waktu (`pki/join.lock`). Join kedua ditolak sebelum menyentuh pending key, agar tidak mengganti kunci yang sudah diikat master ke token.
- **Pending key hilang** (join terputus, lalu `pki/` terhapus atau data dir dibuat ulang). Retry dengan token yang sama ditolak karena master mengikat token ke kunci yang hilang. Pemulihan oleh operator:
  1. `kt get nodes`: node lama harus `NotReady` dengan LAST HEARTBEAT `never`. Bila node itu **pernah** melapor, ini bukan join yang terputus. Node itu punya identitas yang berfungsi, jadi tangani sebagai worker yang hilang (fencing, KON-2.6), jangan join ulang.
  2. `kt describe box NAME` untuk setiap Box: pastikan tidak ada instance di node lama. Node yang belum pernah melapor tidak menerima instance baru (scheduler hanya memakai node yang melapor dalam 30 detik terakhir).
  3. Di worker: pastikan tidak ada `cluster.json`, lalu terbitkan token baru dan join dengan **nama baru**. Sertifikat lama tidak bisa dipakai siapa pun karena kuncinya hilang.
  4. Registrasi lama tetap tercatat sebagai `NotReady`. Perintah admin untuk menghapusnya (`reset-join`/hapus node) menyusul setelah prosedur fencing dan pemulihan teruji.
- **Nama node huruf kecil (lab).** Worker yang join sebelum validasi nama dengan nama berhuruf besar tetap berjalan, tetapi join ulang dengan nama itu ditolak. Re-enrollment dengan nama huruf kecil:
  - **Hanya untuk node tanpa assignment.** Periksa `kt describe box` untuk setiap Box. Master tetap menghitung instance di node lama, dan volume milik node lama tetap terikat ke nama itu. Kosongkan dulu node itu dengan `kt node drain` (instance bervolume tetap tinggal sampai pemindahan volume tersedia di KON-2.5); node yang masih punya instance bervolume jangan di-re-enroll.
  - Langkah: hentikan `worker run` di node lama; pindahkan `<data-dir>/cluster.json` dan `<data-dir>/pki` ke cadangan; terbitkan token baru; `node join --name <nama-huruf-kecil>`; jalankan `worker run`. Saat start, agent membersihkan container sisa. Registrasi lama tetap `NotReady` dan tidak menerima instance.
- **Token** sekali pakai. Bisa juga lewat env `KONTINER_JOIN_TOKEN`, agar tidak tampil di daftar proses.

## Jalankan worker sebagai layanan systemd

Langkah berikut memasang unit secara manual setelah worker join.

Pasang binary di `/usr/local/bin/kt` dan salin [unit worker](../examples/systemd/kontiner-worker.service) dari root repositori. Unit membutuhkan hasil `kt node join` di direktori data, lalu menjalankan agent sebagai root untuk mengelola namespace, mount, dan jaringan host. `Delegate=yes` memberi worker akses ke cgroup yang didelegasikan systemd.

Unit menjalankan `kt worker run --systemd` dengan `Type=notify`. systemd
menerima sinyal siap setelah worker selesai inisialisasi lokal dan membuka
endpoint metrik jika dikonfigurasi. Untuk memeriksa koneksi ke control plane,
lihat status node di `kt get nodes`.

```sh
sudo install -m 0644 examples/systemd/kontiner-worker.service /etc/systemd/system/
sudo systemctl daemon-reload
sudo systemctl enable --now kontiner-worker
sudo systemctl status kontiner-worker
sudo journalctl -u kontiner-worker -n 50 --no-pager
```

Untuk direktori atau alamat khusus, isi `/etc/kontiner/worker.env` sebelum menyalakan unit. Sesuaikan contoh dengan host:

```ini
KONTINER_WORKER_DATA_DIR=/mnt/btrfs/kontiner-worker
KONTINER_WORKER_ADVERTISE=10.0.0.12
KONTINER_WORKER_METRICS_LISTEN=10.0.0.12:9108
```

Pakai direktori yang sama saat preflight, join, dan menjalankan layanan. Untuk data pada mount lain, tambahkan `RequiresMountsFor=/mnt/btrfs/kontiner-worker` pada bagian `[Unit]` lewat `sudo systemctl edit kontiner-worker`. Alamat advertise ditentukan otomatis bila dikosongkan. Endpoint metrik opsional dan sebaiknya di-bind ke alamat privat.

Untuk memindahkan worker yang sudah berjalan, hentikan proses `kt worker run` lama sebelum menyalakan unit dengan direktori data yang sama. Gunakan `sudo systemctl restart kontiner-worker` untuk memuat binary atau konfigurasi baru. Saat start kembali, worker membersihkan instance runtime yang tertinggal dan merekonsiliasi workload; rencanakan jeda layanan jika workload hanya punya satu replika. Untuk mode standalone manual, lihat [Mode standalone](#mode-standalone-tanpa-master).

## Perilaku worker terhubung

`worker run` dalam mode terhubung:
- **Sinkronisasi.** Setiap `--sync-interval` (default 2s), agent mengirim heartbeat (versi, alamat, disk), mengambil assignment, menjalankannya, dan melaporkan status instance.
- **Alamat.** `--advertise` adalah alamat yang dipakai ingress untuk menjangkau node. Default: IP lokal yang dipakai untuk mencapai master.
- **Master tak terjangkau.** Instance yang berjalan tetap berjalan.
- **Node di-fence.** Semua instance dihentikan, karena master mungkin sudah menjalankannya di tempat lain.
- **Instance tak terdaftar.** Instance yang tidak lagi tercantum di assignment dihentikan.
- **Btrfs.** `--allow-non-btrfs` hanya untuk lab atau pengembangan. Flag ini mengizinkan data dir di filesystem selain Btrfs. Volume menjadi direktori biasa: tanpa snapshot dan tanpa move.

Menjalankan container:
- **Image.** Ditarik dari registry privat hanya lewat HTTPS, berdasarkan digest. Platform dan digest setiap layer (terkompresi dan diff ID) diperiksa sebelum image dipakai. Referensi image wajib menyebut host registry. Layer diekstrak tanpa bisa keluar dari rootfs (path `..`, symlink, hard link), whiteout OCI diterapkan, dan device node dilewati.
- **Kredensial pull.** `<data-dir>/registry-auth.json` (wajib 0600; hanya kredensial pull worker, bukan kredensial push CI):

  ```json
  {"registries": {"registry.lab.example": {"username": "worker", "password": "..."}}}
  ```

  CA privat registry (bila bukan CA publik) di `<data-dir>/registry-ca.pem`.
- **Isolasi.** Namespace PID, mount, UTS, IPC, network, cgroup, dan user. Seluruh capability lepas, `no_new_privs`, seccomp (denylist syscall berbahaya), path `/proc` dan `/sys` sensitif ditutup. User dari `USER` image.
- **User namespace.** Default aktif (`--userns=false` untuk mematikan): UID/GID container 0–65535 = host 100000–165535 di setiap worker, sehingga pemilik file volume tetap sama saat move. Data dir, `instances/`, dan `volumes/` dibuat dapat ditelusuri (mode 0711, tidak dapat dibaca isinya) agar root namespace dapat mencapai rootfs dan volume.
- **Resource.** Memori dibatasi `limits.memory`, atau `requests.memory` bila limit tidak diisi. CPU dibatasi hanya bila `limits.cpu` diisi. PIDs default 4096 (`limits.pids`). cgroup di `/sys/fs/cgroup/kontiner/<instance>`.
- **Volume.** Dibuat saat pertama dipakai, dengan pemilik dan mode dari direktori image di mount path. Satu writer: instance kedua ditolak selama volume dipegang. Reservasi dilepas hanya setelah runc tidak lagi mengenal container.
- **Readiness.** Tanpa probe: ready begitu proses berjalan. Dengan probe HTTP: diperiksa dari dalam network namespace container (`127.0.0.1:<port>`).
- **Stop.** SIGTERM, lalu SIGKILL setelah 10 detik. Status `VolumesUnmounted` baru dilaporkan setelah container hilang, volume dilepas, dan rootfs dibuang. Bila pembersihan gagal, volume tetap dilaporkan terpasang dan pembersihan dicoba lagi.
- **Log.** stdout/stderr ke `<data-dir>/instances/<instance>/logs` (buffer berputar).

### Registry privat di worker

Registry berjalan sebagai *bootstrap container*: dikelola agent langsung, di mode standalone maupun terhubung, tanpa master. Container ini terpisah dari workload: punya direktori instance, state runc, dan cgroup sendiri (`/kontiner-bootstrap`), sehingga assignment master tidak pernah melihat atau menghentikannya.

1. **Image registry dari berkas.** Registry belum ada, jadi image-nya tidak bisa ditarik dari registry itu sendiri. Salin image ke worker sebagai OCI layout atau arsip `docker save`, lalu impor ke cache lokal:

   ```sh
   skopeo copy docker://docker.io/library/registry:3 oci:/tmp/registry-oci   # di mesin yang punya akses
   sudo kt image import /tmp/registry-oci                               # mencetak sha256:...
   ```

   Lapisan image diverifikasi seperti saat pull. Untuk OCI layout, digest yang dicetak sama dengan digest di registry asal.

2. **Konfigurasi.** Image dipin berdasarkan digest, jadi registry start dari cache tanpa jaringan:

   ```sh
   sudo kt registry init --image docker.io/library/registry@sha256:... \
     --cert /etc/kontiner/registry.pem --key /etc/kontiner/registry-key.pem --listen :5000
   ```

   Perintah ini menulis `<data-dir>/bootstrap/kontiner-registry.yaml` (Box registry dengan volume `kontiner-registry-data` di `/var/lib/registry`) dan `<data-dir>/registry/front.json`.

3. **Kredensial.** Peran `push` (CI: baca dan tulis) dan `pull` (worker: hanya baca). Secret acak ditampilkan sekali dan disimpan sebagai hash SHA-256. Perubahan berlaku tanpa restart.

   ```sh
   sudo kt registry user add ci --role push
   sudo kt registry user add worker-a --role pull
   sudo kt registry user list        # juga: rotate NAME, remove NAME
   ```

4. **Restart agent** (`kt worker run`).

Cara kerjanya:

- **Tidak dipublikasikan.** Container registry punya network namespace sendiri dan tidak membuka port di host. Satu-satunya jalan masuk adalah front HTTPS di agent, yang meneruskan ke `127.0.0.1:5000` di dalam namespace container.
- **Front.** Front hanya melayani `/v2/` lewat HTTPS. Setiap request wajib Basic auth. Peran `pull` hanya boleh GET/HEAD (selain itu 403 `DENIED`). Kredensial tidak diteruskan ke registry. Setiap penulisan dicatat di log agent. Sertifikat dimuat ulang saat berkasnya berubah; sertifikat baru yang rusak diabaikan. Bila registry belum ready, front menjawab 503 dengan `Retry-After`.
- **Worker lain** memakai kredensial `pull` di `registry-auth.json` (lihat di atas) dan CA sertifikat front di `registry-ca.pem` bila CA-nya privat.
- **Agent restart.** Container yang tertinggal dihapus, volume dilepas, rootfs dibuang, dan instance dilaporkan `Failed` agar master menggantinya.

Uji smoke runc nyata (root, runc, data dir di Btrfs):

```sh
sudo KONTINER_RUNC_SMOKE=1 KONTINER_SMOKE_DIR=/mnt/btrfs/smoke \
  go test ./internal/executor -run 'TestRuncSmoke|TestStandaloneSmoke|TestRegistrySmoke|TestLifecycleSmoke' -v
```

`TestLifecycleSmoke` adalah penerimaan KON-1.7: instance tidak ready selama probe gagal dan menjadi ready setelah probe lulus; proses yang di-SIGKILL tercatat `killed by SIGKILL`; proses yang keluar dengan kode 7 tercatat `exited with code 7`, dan log stdout/stderr tetap terbaca (juga setelah instance dilupakan); setelah kegagalan maupun restart agent (executor baru di atas direktori yang sama selagi container masih berjalan), tidak tersisa container runc, rootfs, cgroup, atau reservasi volume, dan volume langsung dapat dipakai instance baru.

`TestRegistrySmoke` adalah penerimaan KON-1.3: image registry diimpor dari berkas (referensinya menyebut host yang tidak ada), berjalan sebagai bootstrap container tanpa master, CI push dengan kredensial push, worker pull dengan kredensial pull, kredensial pull tidak bisa push, dan blob tersimpan di volume registry. Registry di uji ini adalah pengganti kecil dari go-containerregistry (`internal/executor/testdata/registryapp`), karena uji tidak dapat mengunduh image Distribution.

`TestStandaloneSmoke` adalah penerimaan KON-1.2: tanpa master, Box di direktori boxes berjalan sebagai container OCI nyata, menjadi ready, mempertahankan data volume saat spec berubah, dan berhenti saat berkas dihapus.

## 3. Verifikasi

Dari host dengan context operator:

```sh
kt get nodes
kt describe node worker-a
```

Node harus tampil `Ready`: node itu melapor dalam 30 detik terakhir dan tidak di-fence, cordon, drain, atau dalam tekanan disk. Node yang belum pernah melapor atau berhenti melapor tampil `NotReady` dan tidak menerima instance baru.

## Operasi node

Semua perintah memakai identitas operator.

| Perintah | Efek |
| --- | --- |
| `kt node cordon worker-a` | Hentikan penempatan baru; instance yang berjalan tetap hidup. |
| `kt node drain worker-a [--wait]` | Cordon, lalu jalankan operasi converge untuk setiap Box yang punya instance di node itu. Replika stateless diganti di node lain (pengganti ready dulu, sesuai `maxSurge`/`maxUnavailable`), baru yang lama dihentikan. Instance bervolume tetap di node itu bersama datanya dan ditampilkan sebagai *blocked* sampai pemindahan volume tersedia (KON-2.5). `--wait` menunggu sampai hanya instance blocked yang tersisa. |
| `kt node uncordon worker-a` | Kembalikan ke pool: hapus cordon dan drain. Node fenced tetap tidak dijadwalkan sampai di-unfence. |
| `kt node fence worker-a` | Isolasi node yang diduga gagal: fence epoch naik sehingga laporan dan permintaan node itu ditolak, dan agent menghentikan semua instance begitu tersambung lagi. Instance dan volume yang dipegang node dicatat. Replika stateless langsung diganti di node lain; instance bervolume **tidak**, karena node yang terpartisi mungkin masih menulis. |
| `kt node unfence worker-a --method stop\|power\|storage --all` | Cabut fence dengan bukti bahwa semua instance yang dicatat sudah berhenti dan semua volumenya sudah di-unmount (`stop`: dihentikan agent/operator, `power`: host dimatikan, `storage`: storage dilepas). `--all` menyatakan bukti mencakup seluruh daftar saat fence; atau sebutkan `--instances` dan `--volumes`. Bukti yang kurang ditolak. Node tetap cordon; uncordon setelah node dipastikan sehat. Bukti yang diterima melepas volume untuk instance pengganti. |

Fence tidak otomatis: heartbeat yang hilang hanya menghentikan penempatan baru ke node itu (node tidak lagi dianggap live). Operator memutuskan fence, lalu menyediakan bukti stop sebelum takeover workload bervolume. Setiap drain, fence, dan unfence dicatat di log master dengan identitas pemanggil (`audit: ...`).

Upgrade worker dilakukan satu node setiap kali: cordon, drain, upgrade, lalu kembalikan ke pool setelah kapasitas pengganti dipastikan. Lihat [upgrade bertahap](upgrade.md).
