# Deployment lab

**Status** — Gabungan perintah yang sudah ada dan rancangan. Perintah bertanda
✅ sudah tersedia di binary `kt`. Perintah lainnya mengikuti rancangan
dan menunggu API master (KON-2.2) serta reconciler Box. Cek dengan
`kt help`.

Panduan ini membangun cluster lab terkecil yang menjalankan semua fitur MVP:
satu master, tiga worker Btrfs, satu ingress, dan Box observability. Topologi
yang sama dipakai untuk [uji kegagalan](testing.md).

## Topologi

| Host | Peran | Catatan |
| --- | --- | --- |
| `master-1` | API, controller, etcd, registry | Container bootstrap dari image cache lokal |
| `w1`, `w2`, `w3` | Worker aplikasi | Btrfs untuk `/var/lib/kontiner`, cgroup v2 |
| `ing-1` | Worker ingress (NGINX) | Dapat digabung dengan worker aplikasi di lab kecil |

Keputusan yang harus diambil sebelum mulai: subnet dan domain privat
(contoh: `kontiner.internal`), domain publik lab (contoh: `lab.example`),
lokasi backup off-node, dan dukungan floating IP.

## 1. Siapkan host

Di setiap host:

1. Pasang binary yang sama di semua host dan catat versinya:
   `kt version` ✅. Master dan worker harus satu versi major. Worker
   boleh tertinggal paling banyak satu versi minor dan tidak boleh lebih baru
   dari master (lihat [upgrade worker](upgrade.md)).
2. Format filesystem data worker sebagai Btrfs dan mount ke
   `/var/lib/kontiner`.
3. Jalankan preflight dan perbaiki setiap FAIL: `kt worker preflight` ✅.

## 2. Bootstrap master

```sh
kt master init --data-dir /var/lib/kontiner   # ✅ CA dan token store
kt node token create --ttl 1h                 # ✅ token sekali pakai, satu per worker
```

`master init` membuat CA cluster (berlaku 10 tahun) di
`/var/lib/kontiner/master/pki`. Backup `ca.key` secara offline. Siapa pun yang
memegang kunci ini dapat menerbitkan identitas worker. Langkah berikutnya
(etcd, API, dan registry sebagai container bootstrap) mengikuti
[setup master](setup-master.md).

## 3. Join worker

Untuk tiap worker, buat satu token, lalu:

```sh
kt node join --server https://kontiner.lab.example --token <TOKEN> --name w1 --label zone=lab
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
cluster menampilkan ketiga worker dan panel "Target scrape turun" bernilai 0.

## 5. Workload uji

Deploy Box contoh `notes` dari [DESIGN.md](../DESIGN.md) (Volume, Workload,
Service, Ingress), lalu buka `https://notes.lab.example/`. Tambahkan workload
stateless `web` dengan `scaling: { mode: horizontal }` untuk menguji HPA.

## 6. Sebelum dipakai

- Jadwalkan backup etcd, Vault, dan registry, lalu uji restore sekali.
- Catat tanggal kedaluwarsa sertifikat dan rencanakan
  [rotasi](certificates.md).
- Jalankan [uji kegagalan](testing.md) dan catat hasilnya.
