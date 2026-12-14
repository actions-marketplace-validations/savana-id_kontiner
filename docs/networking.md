# Jaringan dan Service

**Status** — Rancangan. Lihat [DESIGN.md](../DESIGN.md) untuk detail.

Setiap worker menjalankan bridge lokal dan veth untuk tiap instance, lalu menyediakan port backend pada IP privat. NGINX ingress — yang sendiri berjalan sebagai container (Box Kontiner) — meneruskan trafik ke `workerIP:publishedPort`.

## Service (privat)

Service memberi nama privat stabil ke kumpulan replika yang ready.

```yaml
apiVersion: kontiner.io/v1alpha1
kind: Service
metadata:
  name: notes
spec:
  workload: notes
  protocol: http
  port: 8080
  targetPort: 3000
```

- NGINX melakukan round-robin ke backend, lalu ke port aplikasi di container.
- Hanya generasi instance terkini yang ready masuk ke backend. Tanpa backend ready, NGINX mengembalikan HTTP 503.
- DNS privat mengarahkan `notes.svc.kontiner.internal` ke alamat ingress privat.

## Ingress (publik) dan TLS

Ingress memetakan hostname/path publik ke sebuah Service dan menangani TLS.

```yaml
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

Sertifikat dan kunci TLS disimpan di **Vault**; agent ingress mengambilnya dengan policy terpisah dan memantau masa berlaku. Validasi konflik hostname/path dilakukan saat apply.

## Pembaruan NGINX

Perubahan rute di-coalesce, divalidasi dengan `nginx -t`, lalu reload. Konfigurasi aktif dipertahankan bila pembaruan gagal. Untuk penghentian terencana, tunggu pengakuan ingress dan drain berbatas waktu; endpoint lama tidak dipakai ulang sampai proxy menariknya.

## Selama move

Alamat Service tetap stabil saat workload berpindah worker. Endpoint lama ditarik dari backend sebelum instance baru dipublikasikan; backend baru muncul setelah readiness.

## HA ingress (opsional)

Mulai dari satu NGINX. Untuk dua NGINX, gunakan floating IP atau load balancer eksternal yang memilih ingress sehat dengan konfigurasi terbaru. Versi awal mendukung HTTP(S).
