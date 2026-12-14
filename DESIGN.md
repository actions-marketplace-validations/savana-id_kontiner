# Desain Kontiner

**Status** — Usulan arsitektur. CLI, API, dan manifest di bawah adalah rancangan.

Kontiner menjalankan aplikasi dalam container Linux, memindahkan workload beserta volume antar-worker, dan memberikan alamat layanan yang stabil. Target awalnya adalah satu master, dua worker Linux, satu NGINX, dan satu operator atau tim yang saling dipercaya. Pemindahan workload stateful dilakukan dengan menghentikan instance sumber dan membuat instance baru di tujuan. Data di volume bernama ikut pindah.

Bocker menjadi referensi untuk pola cgroup, namespace, bridge/veth, dan snapshot Btrfs. Kontiner menggunakan cgroup v2, bundle OCI, dan `runc` sebagai runtime. [Bocker](https://github.com/p8952/bocker/blob/master/bocker) · [Linux cgroup v2](https://docs.kernel.org/admin-guide/cgroup-v2.html) · [runc](https://github.com/opencontainers/runc)

## Control plane dan data plane

```mermaid
flowchart LR
    CLI[kontiner CLI] --> API
    subgraph Master["Master · control plane"]
        API[API dan autentikasi]
        C[Scheduler dan controller]
        E[(etcd)]
        API <--> E
        C <--> E
    end
    subgraph Workers["Worker · data plane"]
        A["Worker A · agent, runc, Btrfs"]
        B["Worker B · agent, runc, Btrfs"]
        N[NGINX pada worker ingress]
        N --> A
        N --> B
        A <-->|Snapshot volume| B
    end
    A <-->|Assignment dan status| API
    B <-->|Assignment dan status| API
    API -->|Versi konfigurasi rute| N
    U[Klien publik dan privat] --> N
    A & B --> V[Vault]
    A & B --> R[OCI registry]
```

| Komponen | Tanggung jawab |
| --- | --- |
| Master | Autentikasi, validasi manifest, penjadwalan, rekonsiliasi, autoscaling, koordinasi operasi, dan publikasi konfigurasi rute. |
| etcd | Menyimpan desired state, revisi, penempatan, kepemilikan volume, status operasi, dan versi rute. Observasi yang berubah cepat diringkas agar tidak membebani etcd. |
| Worker | Menjalankan runtime, mengatur cgroup dan jaringan, menarik image, memasang volume, menjalankan init, dan melaporkan status, metrik, serta endpoint. |
| Worker ingress | Mengelola konfigurasi NGINX, TLS, dan trafik langsung ke worker aplikasi. Peran ingress dapat digabung dengan worker aplikasi pada cluster awal. |
| Vault, registry, penyimpanan backup, dan stack observability | Layanan infrastruktur dengan data dan prosedur startup mandiri agar cluster dapat dipulihkan dari kondisi kosong. Prometheus menyimpan metrik, Grafana Loki menyimpan log, dan Grafana menyajikan dashboard bawaan, masing-masing dengan retensi mandiri. Semua layanan ini dijalankan sebagai container OCI, bukan paket pada host. |

Semua dependensi dijalankan sebagai container OCI, bukan paket pada host. Dependensi fondasi — etcd, API master, registry, dan Vault — dimulai sebagai container bootstrap yang dikelola langsung oleh agent dari image cache lokal sebelum control plane tersedia, memakai volume Btrfs bernama untuk datanya. Setelah control plane berjalan, layanan lain — Prometheus, Loki, Grafana, dan NGINX ingress — dideploy dan dikelola sebagai Box Kontiner biasa. Setiap layanan infrastruktur menyimpan state pada volume bernama dengan prosedur startup mandiri agar cluster dapat dipulihkan dari kondisi kosong, dan di-pin ke worker yang sesuai memakai label dan penempatan.

Worker membuka koneksi mTLS ke API dan hanya membaca assignment serta mengirim status miliknya. Assignment membawa ID workload dan instance, revisi, generasi penempatan, image digest, resource, dan referensi volume serta Vault. Controller mengabaikan status dari generasi lama. Gunakan transaksi compare-and-swap etcd untuk mutasi yang berkonflik, dan simpan kemajuan operasi sebelum berpindah fase. Setelah koneksi terputus, worker mengambil snapshot assignment terbaru lalu kembali mengikuti perubahan. [API etcd](https://etcd.io/docs/v3.6/learning/api/)

Scheduler mempertimbangkan resource request, arsitektur CPU, label, status drain, ruang disk, dan lokasi volume. Utamakan penyebaran replika stateless antar-worker bila kapasitas cukup. Worker yang tidak memenuhi prasyarat tetap terlihat dengan alasan penolakan. `node cordon` menghentikan placement baru. `node drain` memindahkan workload stateless dan menampilkan volume stateful yang masih memerlukan operasi move.

## Model objek dan lifecycle

| Objek | Identitas dan kegunaan |
| --- | --- |
| Box | Bundel bernama ber-ID stabil yang mengelompokkan beberapa objek (Volume, Workload, Service, Ingress) sebagai satu unit deploy. Revisi box mencatat daftar anggota beserta revisi masing-masing sehingga bundel dapat di-apply, di-rollback, dan dihapus bersama. |
| Workload | Nama dan ID stabil, jumlah replika, strategi rollout, referensi volume, serta konfigurasi scaling. |
| Revision | Snapshot konfigurasi deployment, termasuk image digest dan profil init yang telah di-resolve. |
| Instance | Satu eksekusi workload dengan ID unik, worker, generasi, root filesystem, namespace, cgroup, dan endpoint. |
| Volume | Data persisten dengan ID, node pemilik, generasi kepemilikan, status attachment, dan riwayat backup. |
| Service | Nama privat stabil dan kumpulan endpoint instance yang ready. |
| Ingress | Hostname, path HTTP, sertifikat TLS, dan Service tujuan. |
| Operation | ID, fase, target, hasil, dan alasan gagal untuk operasi asinkron. |

- **Apply dan rollback.** Apply menyimpan revisi yang diinginkan. Rollback menjalankan revisi sebelumnya dengan data volume saat ini. Untuk stateless, gunakan maksimal satu instance tambahan per rollout dan tunggu readiness sebelum menghentikan instance lama. Untuk single-writer, hentikan instance lama sebelum membuat penggantinya.
- **Restart.** Keluarkan endpoint dari NGINX dan lakukan drain. Hentikan proses, konfirmasi cgroup kosong, lepas mount, lalu hapus instance. Buat instance dengan ID baru dari revisi yang sama, pasang kembali volume, ambil konfigurasi Vault, jalankan init, lalu publikasikan endpoint ketika ready.
- **Stop dan start.** Stop menyimpan desired state berhenti dan menghapus instance. Start membangun instance baru dari spec yang tersimpan.
- **Delete.** Hapus workload dan rute. Volume memiliki siklus hidup sendiri dan penghapusannya menggunakan perintah eksplisit.
- **Box.** Apply box membuat revisi box yang mencatat anggota dan revisi tiap objek, lalu menjalankan rollout dalam urutan Volume, Workload, Service, Ingress dan menunggu readiness anggota sebelum lanjut. Rollback box mengembalikan seluruh anggota ke revisi box sebelumnya sebagai satu operasi, mengikuti aturan rollout per objek. Delete box menghapus Workload, Service, dan Ingress anggota, sedangkan Volume tetap mengikuti siklus hidupnya sendiri dan dilepas dari box tanpa terhapus. Setiap objek tetap dapat dilihat dan dipantau sendiri, tetapi box menjadi satuan apply; mutasi langsung pada anggota milik box ditolak kecuali melalui apply atau rollback box agar revisi box dan revisi anggota tetap selaras.
- **Probe.** Startup probe memberi waktu untuk inisialisasi. Readiness mengatur keikutsertaan dalam Service. Liveness yang gagal berulang memicu penggantian instance dengan backoff. Daftar workload membedakan replika desired, running, dan ready.

## Runtime, image hub, dan batas akses

Worker Linux memakai systemd dan cgroup v2 dengan subtree yang didelegasikan. Agent mengatur PID, mount, UTS, IPC, serta network namespace, resource limit (CPU, RAM, PIDs), dan perangkat. Terapkan user namespace dengan rentang UID/GID yang konsisten antar-worker untuk volume yang dapat dipindah. Jika worker tujuan tidak mendukung pemetaan yang sama, tolak move saat preflight.

Default workload memakai user non-root, capability minimum, seccomp, dan `no_new_privs`. Host mount, socket runtime, dan container privileged berada di luar API awal. Root filesystem dapat ditulis secara sementara, dengan opsi read-only untuk aplikasi yang mendukungnya. Simpan stdout/stderr dengan batas ukuran dan retensi. Pisahkan peran operator baca, deploy, dan admin. Audit deploy, exec, rotasi kredensial, restore, serta perubahan kepemilikan volume. Gunakan token enrollment sekali pakai dan sertifikat worker yang dapat dirotasi.

Gunakan CNCF Distribution melalui HTTPS sebagai image hub privat. CI mendapat hak push dan worker mendapat hak pull. Resolve tag ke digest saat apply, cek platform dan digest saat pull, dan buat cache rootfs per digest. Runtime memakai tooling OCI yang menangani layer dan whiteout. Lindungi digest yang masih diperlukan oleh rollout atau rollback dari garbage collection. [CNCF Distribution](https://distribution.github.io/distribution/)

## Storage, move, dan pemulihan

Gunakan subvolume Btrfs untuk setiap volume bernama. Buat rootfs sementara dari image cache. Data aplikasi yang harus bertahan setelah restart berada di volume bernama. Setiap volume memiliki satu pemilik dan paling banyak satu attachment writable. Volume beberapa mount harus berpindah sebagai satu operasi.

1. **Prepare.** Validasi kapasitas, ruang staging, pemetaan UID/GID, dan kompatibilitas worker. Pull digest yang sama dan kirim snapshot baseline read-only sambil sumber masih berjalan.
2. **Quiesce.** Tarik endpoint sumber, tunggu drain dengan batas waktu, lalu hentikan aplikasi. Pastikan proses berhenti dan semua volume dilepas. Kirim snapshot final, secara incremental bila baseline cocok.
3. **Commit.** Setelah receiver sukses dan seluruh snapshot final terverifikasi, commit semua generasi kepemilikan volume dan penempatan dalam satu transaksi. Tujuan meminta otorisasi generasi terbaru sebelum mounting.
4. **Activate.** Buat snapshot writable di tujuan, mount volume, ambil konfigurasi Vault, lalu jalankan init. Rute kembali tersedia setelah readiness.
5. **Cleanup.** Terapkan retensi pada snapshot sumber. Bersihkan transfer parsial dan artefak staging berdasarkan ID operasi.

Sebelum commit, abort yang terverifikasi boleh mengaktifkan sumber kembali. Sesudah commit, pemulihan mengacu pada tujuan sebagai pemilik. Move balik memerlukan transfer data terbaru dari tujuan. Timeout heartbeat hanya menyatakan node tidak terjangkau. Jika sumber hilang sebelum konfirmasi berhenti, blokir attachment baru sampai sumber dihentikan secara terverifikasi, misalnya lewat power fencing. Generasi mencegah eksekusi assignment lama saat agent tersambung kembali. Fencing menghentikan writer yang terisolasi dari control plane. [Btrfs send/receive](https://btrfs.readthedocs.io/en/latest/Send-receive.html)

**Backup dan restore.** Simpan backup volume di luar worker, dengan waktu snapshot, checksum, retensi, dan status verifikasi. Database dapat memakai backup native atau hook quiesce. Restore ke ID volume baru dan verifikasi sebelum promosi. Backup etcd, Vault, dan registry mengikuti jadwal terpisah. Uji restore control plane secara terisolasi, hentikan assignment lama dan rekonsiliasi kepemilikan aktual sebelum mengizinkan penempatan baru. Target kehilangan data (RPO) dan waktu pulih (RTO) ditentukan per deployment. [Pemulihan etcd](https://etcd.io/docs/v3.6/op-guide/recovery/)

## Service, jaringan, dan load balancer

Setiap worker menjalankan bridge lokal dan veth untuk tiap instance. Worker menyediakan port backend pada IP privat. Agent mengalokasikan port secara unik per node dan menyimpan reservasinya sampai rute lama ditarik. Firewall membatasi backend ke ingress dan jaringan internal yang diizinkan. Sediakan DNS privat yang mengarahkan nama Service ke alamat ingress privat. Gunakan segmentasi jaringan host untuk deployment awal.

- **Service** mengarahkan `notes.svc.kontiner.internal:8080` ke replika ready. NGINX melakukan round-robin ke `workerIP:publishedPort`, diteruskan ke port aplikasi di container.
- **Ingress** memetakan `https://notes.lab.example/` ke Service dan menangani TLS. Pilih Vault sebagai penyimpanan sertifikat dan kunci TLS untuk versi awal. Agent ingress mengambilnya dengan policy terpisah dan memantau masa berlaku.
- **Publikasi endpoint.** Hanya generasi instance terkini yang ready dapat masuk ke backend. Jika Service tanpa backend ready, NGINX mengembalikan HTTP 503. Validasi konflik hostname/path saat apply.
- **Pembaruan NGINX.** Coalesce perubahan, validasi kandidat dengan `nginx -t`, lalu reload dan laporkan generasi yang aktif setelah worker baru menjalankan konfigurasi. Pertahankan konfigurasi aktif bila pembaruan gagal. Untuk penghentian terencana, tunggu pengakuan ingress yang sedang melayani dan drain berbatas waktu. Bila drain gagal, operasi terencana berhenti dengan alasan yang terlihat. Jangan gunakan kembali endpoint lama sampai proxy sudah menariknya.
- **HA ingress.** Awali dengan satu NGINX. Untuk dua NGINX, floating IP atau load balancer eksternal memilih ingress yang sehat dan telah menerapkan konfigurasi yang dibutuhkan. NGINX memilih replika aplikasi. Versi awal mendukung HTTP(S). [NGINX upstream](https://nginx.org/en/docs/http/ngx_http_upstream_module.html) · [Reload NGINX](https://nginx.org/en/docs/control.html)

## Vault dan inisialisasi ala Incus

Simpan konfigurasi biasa di revisi workload dan referensi secret di spec. Gunakan Vault KV v2 dan policy per workload. Identitas worker hanya boleh memperoleh akses secret workload yang ditugaskan kepadanya. Render secret dalam tmpfs dengan izin sesuai UID aplikasi. Penyediaan secret wajib gagal secara tertutup sebelum aplikasi dipublikasikan, dan operator dapat mengganti secret melalui rolling restart. Hindari menyimpan nilai secret dalam event, log, manifest, backup volume, atau cloud-init seed. Definisikan batas pemakaian konfigurasi lama saat Vault tidak tersedia per aplikasi. [Vault Agent](https://developer.hashicorp.com/vault/docs/agent-and-proxy/agent)

**Init native.** Profil menyediakan file dan perintah bootstrap. Override workload diterapkan saat membuat revisi. Init berjalan setelah network, mount, dan secret tersedia, dengan batas waktu dan isolasi workload. Init dijalankan pada setiap instance baru, termasuk restart, move, resize, dan scale-out. Retry dapat mengulang command setelah kegagalan parsial. Command harus idempoten dan migrasi database bersama dijalankan melalui job terpisah. Startup tidak lanjut saat `InitFailed`.

**Cloud-init opsional.** Untuk image sistem yang kompatibel dengan cloud-init, seed NoCloud lokal read-only membawa `vendor-data` dari profil, `user-data` dari workload, dan `meta-data` hasil agent. Gunakan ID instance baru sebagai `instance-id`. Simpan state cloud-init di rootfs sementara. Kontiner tetap mengelola jaringan dan menunggu tahap init yang diperlukan sebelum menyatakan instance ready. [Incus](https://linuxcontainers.org/incus/docs/main/cloud-init/) · [NoCloud](https://docs.cloud-init.io/en/latest/reference/datasources/nocloud.html)

## Scaling

| Mode | Perilaku |
| --- | --- |
| `manual` | Operator menetapkan jumlah replika, resource request, dan limit. |
| `horizontal` | HPA mengatur replika workload stateless di antara nilai minimum dan maksimum menggunakan CPU relatif terhadap CPU request. |
| `verticalRecommend` | Controller memberi rekomendasi CPU dan memori. Operator menyetujuinya melalui revisi baru, lalu mengganti instance atau melakukan move bila node saat ini tidak cukup. |

Worker menghitung penggunaan CPU dari delta counter cgroup. Untuk sampel replika ready yang lengkap, gunakan rasio total CPU terpakai terhadap total CPU request. Jumlah target adalah pembulatan ke atas dari jumlah replika saat ini dikali rasio penggunaan terhadap target, dengan batas min/max. Gunakan cooldown dan stabilisasi untuk scale-down. Tunda scale-down ketika sampel hilang, rollout berlangsung, atau replika belum ready. Laporkan replika yang tidak dapat ditempatkan sebagai pending capacity. Pada versi awal, HPA memiliki minimum satu replika dan setiap workload memilih satu mode scaling.

Rekomendasi vertikal mempertimbangkan penggunaan berkelanjutan, puncak memori, throttling CPU, dan OOM. Pastikan kapasitas untuk penggantian sebelum memulai drain.

## Contoh manifest dan CLI

```yaml
apiVersion: kontiner.io/v1alpha1
kind: Box
metadata:
  name: notes
spec:
  members:
    - { kind: Volume, name: notes-data }
    - { kind: Workload, name: notes }
    - { kind: Service, name: notes }
    - { kind: Ingress, name: notes }
---
apiVersion: kontiner.io/v1alpha1
kind: Workload
metadata:
  name: notes
spec:
  image: registry.lab.example/notes:1.0
  replicas: 1
  resources:
    requests: { cpu: 250m, memory: 128Mi }
    limits: { cpu: 500m, memory: 256Mi, pids: 128 }
  volumes:
    - { name: notes-data, mountPath: /var/lib/notes }
  readiness: { path: /ready, port: 3000 }
  init:
    profile: web-defaults
    command: ["/app/notes", "prepare"]
    timeout: 30s
  secrets:
    - { ref: kv/notes, mountPath: /run/secrets/notes }
  scaling: { mode: verticalRecommend }
---
apiVersion: kontiner.io/v1alpha1
kind: Service
metadata:
  name: notes
spec:
  workload: notes
  protocol: http
  port: 8080
  targetPort: 3000
---
apiVersion: kontiner.io/v1alpha1
kind: Ingress
metadata:
  name: notes
spec:
  host: notes.lab.example
  path: /
  service: notes
  tlsRef: kv/ingress/notes
```

```bash
kontiner context add lab --server https://kontiner.lab.example
kontiner login --context lab
kontiner volume create notes-data --node worker-a
kontiner apply -f notes.yaml --dry-run
kontiner apply -f notes.yaml --wait
kontiner get boxes
kontiner describe box notes
kontiner get workloads
kontiner describe workload notes
kontiner logs notes --phase init
kontiner restart notes --wait
kontiner move notes --to worker-b --wait
kontiner recommend resources notes
kontiner volume backup notes-data --wait
kontiner rollback box notes --wait
kontiner delete box notes
```

Apply dan rollback box mengembalikan satu ID operasi yang mengagregasi operasi tiap anggota; status box melaporkan kemajuan dan alasan gagal per anggota. Mutasi mengembalikan ID operasi. `--wait` menunggu hasil, dan timeout CLI tidak membatalkan operasi. Gunakan `kontiner operation wait OP_ID` untuk melanjutkan pemantauan. Rekomendasi resource diterapkan dengan `kontiner resize notes --recommendation REC_ID --wait`. `get` dan `describe` menyediakan keluaran `-o json`. API memakai kunci idempotensi untuk retry mutasi dan mengembalikan konflik jika operasi pada workload atau volume sedang berlangsung.

## Kegagalan, observabilitas, dan upgrade

| Skenario | Perilaku |
| --- | --- |
| Master atau etcd berhenti | Instance yang berjalan tetap hidup. NGINX mempertahankan rute terakhir dan menggunakan deteksi pasif untuk kegagalan upstream. Mutasi dan assignment baru menunggu pemulihan. |
| Worker terputus | Instance yang berjalan tetap hidup. Agent memerlukan otorisasi terbaru untuk membuat pengganti atau memasang volume writable. Master menarik rute node yang tidak terjangkau dan dapat mengganti replika stateless. |
| Registry atau Vault tidak tersedia | Laporkan dependency yang memblokir startup. Cache image berdasarkan digest boleh digunakan. Secret wajib tetap harus tersedia sesuai policy. |
| Ingress gagal | Workload tetap berjalan. Pada topologi satu ingress, alamat layanan menunggu pemulihan proxy. |
| Disk menipis | Hentikan placement dan staging baru, laporkan tekanan disk, dan bersihkan cache yang tidak direferensikan. Volume aktif dan backup yang masih dalam retensi dilindungi. |

Expose metrik node, penempatan tertunda, probe gagal, restart, disk, volume move, dan generasi ingress. Prometheus sebagai layanan infrastruktur men-scrape endpoint metrik master, worker, agent, dan NGINX melalui discovery target dari API. Metrik domain diekspos oleh exporter Kontiner bawaan pada master dan agent dalam format Prometheus, melengkapi metrik node dan container standar, dengan label domain (workload, instance, volume, box, revisi, operation, dan worker) agar selaras dengan dashboard bawaan dan korelasi log. Grafana menyatukan metrik Prometheus dan log Loki, dengan dashboard bawaan yang di-provision saat startup untuk cluster dan node, workload dan instance, volume serta move, Service/Ingress dan NGINX, scaling/HPA, dan control plane (etcd dan API). Kaitkan event dan log dengan workload ID, instance ID, serta operation ID. Kirim log ke Grafana Loki sebagai layanan infrastruktur dengan label workload, instance, worker, box, revisi, dan operation ID; stdout/stderr lokal tetap tersedia lewat `kontiner logs` saat Loki tidak terjangkau, dan nilai secret tidak boleh masuk log. Sediakan pemeriksaan kompatibilitas master/worker dan versi skema manifest. Uji restore backup sebelum upgrade control plane. Upgrade worker melalui cordon dan drain, satu node setiap kali, dengan pengecekan kapasitas untuk pengganti.

## Tahapan implementasi dan kriteria penerimaan

1. **Runtime pada satu worker.** Jalankan image OCI privat, verifikasi limit dan log, lalu restart. ID instance berubah dan data volume tetap ada.
2. **Master dan dua worker.** Uji enrollment, placement, dan move Btrfs. Putus transfer lalu restart controller di sekitar commit. Operasi harus dapat dilanjutkan dan tujuan hanya dapat menulis setelah handoff.
3. **Service, Ingress, Vault, dan init.** Verifikasi DNS privat, TLS publik, dan config bootstrap. Saat move, alamat tetap stabil dan backend baru muncul setelah readiness. Matikan master saat trafik berlangsung dan verifikasi trafik ke backend sehat tetap berjalan.
4. **Scaling dan pemulihan.** Naikkan beban aplikasi stateless, cek HPA dan drain scale-down, terapkan resize stateful, lalu restore backup ke volume baru. Uji startup saat Vault gagal, worker hilang sebelum commit move, dan penarikan rute saat reload NGINX gagal.
5. **HA bila dibutuhkan.** Gunakan tiga anggota etcd, controller dengan pemilihan leader, endpoint API stabil, dan ingress redundan. Uji kehilangan satu master dan satu ingress secara terpisah.

Keputusan yang masih terbuka untuk deployment adalah subnet dan domain privat, backend backup off-node, target RPO/RTO, metode fencing, dan apakah jaringan mendukung floating IP. Desain MVP mengasumsikan Btrfs lokal, HTTP(S), cluster yang saling dipercaya, dan satu writer per volume. Live migration proses, storage terdistribusi, dan isolasi untuk tenant yang tidak saling percaya berada di luar MVP.
