# Deployment lab

Panduan ini menyiapkan cluster lab dengan satu master, satu worker sistem di
host master, tiga worker node Btrfs, satu ingress, dan Box observability. Topologi
yang sama dipakai untuk [uji kegagalan](testing.md).

## Topologi

| Host | Peran | Catatan |
| --- | --- | --- |
| `master-1` | API, controller, etcd, worker sistem | Bundle `kontiner-control-plane.target` dengan `master-worker-node` |
| `w1`, `w2`, `w3` | Worker node | Btrfs untuk `/var/lib/kontiner`, cgroup v2 |
| `ing-1` | Worker ingress (NGINX) | Dapat digabung dengan worker node di lab kecil |

Keputusan yang harus diambil sebelum mulai: subnet dan domain privat
(contoh: `kontiner.internal`), domain publik lab (contoh: `lab.example`),
lokasi backup off-node, dan dukungan floating IP.

## 1. Siapkan host

Siapkan systemd, cgroup v2, `runc`, `btrfs-progs`, dan tooling jaringan.
Direktori data worker sistem adalah `/var/lib/kontiner-system-worker`, sedangkan
worker node memakai `/var/lib/kontiner`. Keduanya harus di Btrfs; tanpa disk
Btrfs, installer membuat image Btrfs 30G otomatis (untuk lab ini cukup). Gunakan tag rilis yang
sama pada semua host untuk instalasi awal. Installer menjalankan preflight
sebelum memasang service. [Prasyarat worker](setup-worker.md#prasyarat)

## 2. Bootstrap master

Di `master-1`, jalankan [installer master](setup-master.md#instal-master).
Alamatnya default ke IPv4 privat host; pakai `--address 10.0.0.5` bila host
punya beberapa alamat privat. Installer memulai API dan etcd embedded,
mendaftarkan `master-worker-node`, menyiapkan context `kt`, dan mencetak
perintah siap salin untuk memasang worker node. Simpan cadangan privat untuk CA
di `/var/lib/kontiner-master/master/pki`.

## 3. Join worker

Jalankan perintah worker yang dicetak master di `w1`. Untuk `w2` dan `w3`,
buat token baru di master, lalu jalankan perintah yang sama dengan token itu
([installer worker node](setup-worker.md#instal-worker-node)). Nama node default
adalah hostname; pakai `--name` bila perlu.

```sh
sudo -u kontiner-master kt node token create --ttl 1h --data-dir /var/lib/kontiner-master
kt get nodes
```

Worker membuat kunci privatnya sendiri. Hanya CSR yang dikirim, dan kunci
tidak pernah meninggalkan worker. Master menolak worker dengan versi yang
tidak kompatibel sebelum token dipakai. Identitas disimpan di
`/var/lib/kontiner/pki/current`.

## 4. Infrastruktur sebagai Box

Deploy secara berurutan dan tunggu masing-masing ready:

1. Loki (log), lalu [Box observability](../examples/observability/README.md)
   (Prometheus dan Grafana). Build image Grafana di mesin yang bisa mengakses
   grafana.com, karena plugin datasource dipasang saat build.
2. NGINX ingress di `ing-1` dengan pasangan TLS dari Secret Kontiner. Jika lab memakai Vault, pasang plugin dan tunggu sinkronisasi Secret sebelum mengaktifkan Ingress.

Verifikasi: di Grafana, dashboard tersedia di folder **Kontiner**. Panel
cluster menampilkan worker sistem dan ketiga worker node. Jika semua target
scrape sehat, panel "Target scrape turun" bernilai 0.

## 5. Workload uji

Deploy Box contoh `notes` dari [DESIGN.md](../DESIGN.md) (Volume, Workload,
Service, Ingress), lalu buka `https://notes.lab.example/`. Tambahkan workload
stateless `web` dengan `scaling: { mode: horizontal }` untuk menguji HPA.

## 6. Sebelum dipakai

- Jadwalkan backup etcd, Vault, dan registry, lalu uji restore sekali.
- Catat tanggal kedaluwarsa sertifikat dan rencanakan
  [rotasi](certificates.md).
- Jalankan [uji kegagalan](testing.md) dan catat hasilnya.
