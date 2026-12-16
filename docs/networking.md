# Jaringan dan Service

**Status** — IP internal instance, DNS internal, dan Service NodePort sudah tersedia (✅, KON-3.4/3.5). Ingress dilayani satu Traefik yang dipasang dengan `kt setup traefik` (lihat [Ingress](#ingress-publik-dan-tls)); belum diuji di cluster nyata. DNS nama Service (`*.svc.kontiner.internal`) masih rancangan; lihat [DESIGN.md](../DESIGN.md).

## IP internal instance

Setiap instance mendapat IP internal otomatis saat start:

- Master membagi range cluster `10.88.0.0/16` menjadi satu subnet `/24` per worker (`10.88.0.0/24` untuk worker pertama, `10.88.1.0/24` untuk worker kedua, dan seterusnya), jadi IP tidak pernah bentrok antar-worker. Satu worker menampung sampai 253 instance.
- Worker membuat bridge `kontiner0` dengan alamat pertama subnet sebagai gateway (misalnya `10.88.0.1`). Setiap instance dihubungkan ke bridge dengan sepasang veth, lalu mendapat alamat berikutnya yang kosong. Alamat dilepas saat instance berhenti.
- Jaringan dipasang oleh hook runc `kt worker net-attach` sebelum proses aplikasi start, jadi aplikasi sudah punya IP sejak awal.

Lihat IP-nya:

```sh
kt get inst -b redis     # kolom IP; -b/--box: hanya Box redis, -w/--workload: satu Workload
kt describe box redis    # bagian Instances, kolom IP
```

### Siapa yang bisa mengakses

Secara default **Box adalah batas jaringan**: instance hanya bisa terhubung ke instance lain di Box yang sama.

| Dari | Ke IP internal instance |
| --- | --- |
| Instance lain di **Box yang sama** (worker mana pun) | ✅ boleh |
| Instance dari Box lain, meski di worker yang sama | ❌ diblokir |
| Host worker (proses biasa, `curl 10.88.0.2`) | ❌ diblokir |
| Jaringan luar (LAN, internet) dan cluster lain | ❌ diblokir |
| Service NodePort (proxy di worker) | ✅ diteruskan ke instance yang ready |

Untuk menghubungkan dua aplikasi, letakkan keduanya dalam satu Box, atau buka salah satunya lewat NodePort. Belum ada cara untuk mengizinkan akses antar-Box tertentu.

Instance tetap bisa keluar ke jaringan luar (misalnya untuk unduhan) lewat masquerade di worker.

Aturan ini dipasang sebagai dua tabel nftables yang diganti utuh (atomik) setiap kali keanggotaan Box berubah: `bridge kontiner` memfilter lalu lintas antar-instance di worker yang sama (lewat bridge), dan `inet kontiner` memfilter lalu lintas antar-worker serta dari host. Setiap Box punya set alamat sendiri. Instance baru masuk ke set Box-nya sebelum prosesnya start, dan dikeluarkan saat berhenti. Di worker lain, instance baru baru terjangkau setelah worker itu menerima rencana jaringan berikutnya dari master (beberapa detik). IPv6 antar-instance diblokir. Di host yang menjalankan Docker, agent menambahkan pengecualian untuk `10.88.0.0/16` di chain `DOCKER-USER`, karena kebijakan `FORWARD DROP` Docker akan memblokir lalu lintas instance. Isolasi tetap ditentukan oleh tabel `kontiner`.

### Antar-worker

Worker merutekan subnet worker lain lewat alamat worker tersebut (`ip route … via <alamat worker> proto 201`). Alamat worker adalah yang dilaporkannya ke master (`--advertise`, default alamat lokal yang dipakai untuk menjangkau master). Karena rute langsung, **semua worker harus berada di jaringan L2/subnet yang sama** (atau router di antaranya harus tahu rute `10.88.x.0/24`). Overlay (VXLAN/WireGuard) belum tersedia.

### DNS internal

Agent menjalankan DNS di gateway bridge (`10.88.x.1:53`), dan `/etc/resolv.conf` setiap instance menunjuk ke sana. Dari dalam sebuah Box, setiap workload Box itu punya nama:

```
WORKLOAD                          # misalnya redis
WORKLOAD.BOX                      # redis.redis
WORKLOAD.BOX.kontiner.internal    # bentuk lengkap
```

Nama itu me-resolve ke IP semua instance workload tersebut yang **ready**, di worker mana pun, sehingga aplikasi tidak bergantung pada IP yang berubah saat instance diganti.

Nama hanya berlaku **di dalam Box-nya sendiri**. DNS mengenali penanya dari alamat sumbernya. Nama workload Box lain dijawab seolah tidak ada (NXDOMAIN), jadi sebuah Box bahkan tidak bisa mengetahui Box lain yang berjalan. Nama lain diteruskan ke resolver host. Nama Box sendiri diperiksa lebih dulu, jadi workload bernama seperti host publik (misalnya `github` di Box `com`) akan menutupi nama itu di dalam Box tersebut.

### Kebutuhan host

`ip` (iproute2), `nft` (nftables), `nsenter` (util-linux), dan `net.ipv4.ip_forward=1`. `kt worker preflight` memeriksa semuanya. Tanpa `nft` atau `nsenter`, jalankan worker dengan `--network=false`: instance hanya punya loopback, seperti sebelumnya. Mode standalone (tanpa master) tidak memakai jaringan ini.

### Firewall host

Kebijakan default ufw (`deny` untuk incoming dan routed) memblokir tiga hal yang dibutuhkan instance: query DNS ke gateway bridge (gejalanya `EAI_AGAIN` di dalam instance), lalu lintas yang diteruskan dari dan ke instance, serta IP-in-IP (protokol IP 4) dari worker di subnet lain. Bila ufw aktif, `install.sh master|worker` menambahkan aturan berikut, dan di master juga port API:

```sh
ufw allow 9433/tcp comment 'Kontiner API'                         # master saja
ufw allow in on kontiner0 to any port 53 comment 'Kontiner instance DNS'
ufw route allow in on kontiner0 comment 'Kontiner instance traffic'
ufw route allow out on kontiner0 comment 'Kontiner instance traffic'
# di /etc/ufw/before.rules, sebelum COMMIT pada tabel *filter, lalu ufw reload:
-A ufw-before-input -p 4 -j ACCEPT
```

IP-in-IP diterima dari sumber mana pun karena tabel `inet kontiner` sudah membatasinya ke worker yang dikenal. Tambahkan `--open-nodeports` untuk membuka `30000-32767/tcp`, atau `--no-firewall` bila Anda mengelola firewall sendiri. `kt worker preflight` memberi peringatan bila ufw aktif tanpa aturan tersebut. Untuk firewalld, installer hanya mencetak peringatan; buka hal yang sama secara manual.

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

- Traefik melakukan round-robin ke backend, lalu ke port aplikasi di container.
- Hanya instance yang ready masuk ke backend. Tanpa backend ready, Traefik mengembalikan HTTP 503.
- DNS privat mengarahkan `notes.svc.kontiner.internal` ke alamat ingress privat (rancangan).

## Service NodePort (akses dari luar cluster)

Untuk mengakses Service dari host lokal atau LAN, pakai `type: NodePort`:

```yaml
apiVersion: kontiner.io/v1alpha1
kind: Service
metadata:
  name: redis
spec:
  workload: redis
  protocol: tcp
  port: 6379
  targetPort: 6379     # port aplikasi di dalam instance
  type: NodePort
  nodePort: 30379      # opsional; tanpa ini master memilih port kosong terendah
```

- `nodePort` harus di rentang 30000–32767 dan unik di seluruh cluster. Bila port yang diminta sudah dipakai Service lain, apply gagal dengan nama pemiliknya.
- **Setiap worker** membuka port itu di semua alamatnya dan meneruskan koneksi TCP ke instance yang ready (round-robin, mencoba instance berikutnya bila satu tidak menjawab), termasuk instance di worker lain.
- Port tetap sama saat instance diganti atau Box di-update, dan dilepas saat Service dihapus, berhenti menjadi NodePort, atau Box dihapus.
- `kt get svc` menampilkan kolom TYPE dan NODEPORT.

```sh
redis-cli -h 127.0.0.1 -p 30379 ping      # dari host worker
redis-cli -h <alamat-worker> -p 30379 ping   # dari LAN
```

Proxy NodePort adalah satu-satunya jalan dari host, atau dari Box lain, ke IP internal: koneksinya diberi packet mark yang diizinkan firewall. Instance Box lain juga bisa mencapai NodePort lewat alamat worker, karena itu sama dengan akses dari luar.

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
  tlsRef: notes-tls
```

### Memasang Traefik

Satu Traefik melayani **semua** Ingress dari semua Box. Pasang sekali dari mesin operator:

```sh
kt setup traefik                     # port host 80 dan 443
kt setup traefik --http-port 8080 --https-port 8443
kt setup traefik --print             # tampilkan manifest tanpa apply
```

- Traefik berjalan di Box sistem `traefik` (hanya operator), di `master-worker-node` bila cluster memilikinya.
- Worker yang menjalankan Traefik membuka port HTTP dan HTTPS di alamatnya, lalu meneruskannya ke Traefik dengan header PROXY protocol, sehingga log Traefik mencatat alamat klien asli. Arahkan DNS setiap host Ingress ke alamat worker itu.
- Traefik membaca rutenya dari master (`GET /api/v1/ingress/traefik`, provider HTTP Traefik, mTLS dengan identitas peran `ingress` yang hanya boleh membaca rute itu). Ingress baru, backend yang berubah, dan sertifikat baru berlaku tanpa restart, dalam beberapa detik.
- Aman dijalankan ulang: identitas dan port dari instalasi sebelumnya dipertahankan, dan Box yang tidak berubah tidak me-restart apa pun. Bila API di context Anda memakai alamat loopback, berikan `--master-url https://ALAMAT:9433`.

### TLS

`tlsRef` adalah nama Secret Kontiner milik Box yang sama, berisi kunci `tls.crt` dan `tls.key` (PEM). Jika sumbernya Vault, plugin menyinkronkan pasangan itu ke Secret store.

- Host dengan sertifikat dilayani di HTTPS, dan HTTP untuk host itu diarahkan (301) ke HTTPS.
- Host tanpa `tlsRef` dilayani di HTTP saja.
- Bila Secret belum ada atau tidak berisi kedua kunci, host tetap dilayani dengan sertifikat bawaan Traefik dan master mencatat alasannya di log.

Validasi konflik hostname/path dilakukan saat apply.

### Jalur trafik dan isolasi

Box saling terisolasi di jaringan instance. Satu-satunya pengecualian adalah Traefik: firewall setiap worker mengizinkan instance Traefik membuka koneksi ke backend Ingress (IP:port instance di balik Service yang dirujuk Ingress), dan hanya ke port itu. Backend lain dan Service tanpa Ingress tetap tidak terjangkau dari Box `traefik`.

### Pengakuan konfigurasi

Setiap perubahan rute menaikkan nomor generasi. Agent di worker yang menjalankan Traefik membaca dari API Traefik generasi mana yang sudah aktif, lalu mengakuinya ke master. Rollout Box dengan Ingress baru `Succeeded` setelah generasi yang merutekan Ingress itu aktif di Traefik.

## Selama move

Alamat Service tetap stabil saat workload berpindah worker. Endpoint lama ditarik dari backend sebelum instance baru dipublikasikan; backend baru muncul setelah readiness.

## HA ingress (opsional)

Versi ini menjalankan satu Traefik. Untuk dua Traefik nanti, keduanya membaca rute yang sama dari master, dan floating IP atau load balancer eksternal memilih yang sehat. Versi awal mendukung HTTP(S).
