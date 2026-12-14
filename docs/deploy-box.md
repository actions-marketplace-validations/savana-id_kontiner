# Deploy sebuah Box

**Status** — Rancangan; perintah dan manifest di bawah belum diimplementasikan.

Box adalah satuan deploy: satu bundel yang mengelompokkan Volume, Workload, Service, dan Ingress sehingga di-apply, di-rollback, dan dihapus bersama. Lihat [Konsep](concepts.md#box) untuk lingkup Box.

## 1. Siapkan volume

Volume memiliki siklus hidup sendiri, jadi buat lebih dulu bila workload memerlukan data persisten.

```sh
kontiner volume create notes-data --node worker-a
```

## 2. Tulis manifest

Satu file `notes.yaml` dengan dokumen Box diikuti anggotanya.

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

## 3. Apply

```sh
kontiner apply -f notes.yaml --dry-run   # validasi tanpa perubahan
kontiner apply -f notes.yaml --wait      # rollout Volume → Workload → Service → Ingress
```

Apply Box mengembalikan satu ID operasi yang mengagregasi operasi tiap anggota. `--wait` menunggu hasil; timeout CLI tidak membatalkan operasi. Lanjutkan pemantauan dengan `kontiner operation wait OP_ID`.

## 4. Periksa status

```sh
kontiner get boxes
kontiner describe box notes      # kemajuan dan alasan gagal per anggota
kontiner logs notes --phase init
```

## 5. Rollback dan delete

```sh
kontiner rollback box notes --wait   # kembalikan seluruh anggota ke revisi sebelumnya
kontiner delete box notes            # hapus Workload/Service/Ingress; Volume tetap ada
```

Untuk menghapus data, hapus volume secara eksplisit: `kontiner volume delete notes-data`.
