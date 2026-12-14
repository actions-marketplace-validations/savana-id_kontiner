# SDK Go

Package `github.com/savana-id/kontiner/sdk` adalah client Go publik untuk API Kontiner. Package ini dapat diimpor dari modul lain dan hanya bergantung pada library standar Go.

## Versi API

| SDK | API | Endpoint |
| --- | --- | --- |
| `sdk.APIVersion = "v1"` | `/api/v1` | master Kontiner dengan versi yang sama atau lebih baru dalam seri v1 |

## Cakupan

| Method | API | Identitas |
| --- | --- | --- |
| `Apply(ctx, manifest, ApplyOptions)` | `POST /api/v1/apply` | operator, deployer |
| `WaitOperation(ctx, id, WaitOptions)` | `GET /api/v1/operations/{id}/result` (polling) | operator, deployer |
| `OperationResult(ctx, id)` | `GET /api/v1/operations/{id}/result` | operator, deployer |
| `GetOperation(ctx, id)` | `GET /api/v1/operations/{id}` | operator, deployer |
| `GetBox(ctx, name)`, `GetWorkload(ctx, box, workload)` | `GET /api/v1/boxes/{name}` | operator, deployer |
| `ListNodes(ctx)` | `GET /api/v1/nodes` | operator |

## Koneksi

API memakai mutual TLS. CA cluster memverifikasi server, dan sertifikat client dari `kontiner master user create NAME --role operator|deployer` mengidentifikasi pemanggil.

```go
cfg, err := sdk.ConfigFromFiles("https://203.0.113.10:6443", "ca.crt", "client.crt", "client.key")
c, err := sdk.New(cfg) // atau sdk.Config{Server, CACertPEM, CertPEM, KeyPEM} / TLSConfig
```

- **Server.** Hanya `https://host[:port]`, tanpa path, query, atau userinfo. Redirect tidak diikuti.
- **TLS.** Minimal TLS 1.3.
- **Timeout.** `Timeout` membatasi setiap request HTTP (default 30 detik). Lama menunggu operasi dibatasi `context.Context` milik pemanggil.
- **Retry.** Kegagalan transport (jaringan, TLS) dicoba ulang `Retries` kali (default 2). Error API tidak pernah dicoba ulang.

## Apply lalu wait

```go
res, err := c.Apply(ctx, manifest, sdk.ApplyOptions{IdempotencyKey: "shop-" + commitSHA})
if err != nil { ... }
res, err = c.WaitOperation(ctx, res.OperationID, sdk.WaitOptions{})
if err != nil { ... }                       // ctx berakhir, atau error API
if res.Phase != sdk.PhaseSucceeded { ... }  // Failed atau Aborted: lihat res.Reason dan res.Members
```

Contoh lengkap yang dikompilasi ada di `sdk/example_test.go`.

- **`Apply`** kembali segera dengan operasi rollout (`Pending`/`Running`). `Changed=false` berarti manifest sama dengan revisi saat ini dan tidak ada revisi baru.
- **`WaitOperation`** melakukan polling sampai `Succeeded`, `Failed`, atau `Aborted`. Operasi yang gagal bukan error Go; periksa `Phase`. Saat context berakhir, hasil terakhir yang diketahui dikembalikan bersama error context, dan operasi tetap berjalan di master. Kegagalan transport selama polling diabaikan dan polling dilanjutkan.

## Idempotency key

Setiap `Apply` mengirim header `Idempotency-Key`, maksimal 128 karakter.

- **Tanpa key dari pemanggil.** SDK membuat key acak dan memakainya untuk semua retry panggilan itu. Request yang sudah sampai ke master sebelum koneksi putus tidak di-apply dua kali.
- **Retry lintas proses.** Untuk retry lintas proses atau job CI, berikan key sendiri yang stabil (misalnya dari SHA commit). Key yang sama dengan manifest yang sama mengembalikan operasi yang sama. Key yang sama dengan manifest berbeda ditolak `ErrConflict`.
- **Lingkup.** Key berlaku per identitas pemanggil.

## Error

Error dari API bertipe `*sdk.APIError` (`Status`, `Code`, `Message`, `Problems`) dan cocok dengan sentinel lewat `errors.Is`:

| Sentinel | Kode API | Contoh |
| --- | --- | --- |
| `ErrInvalid` | `invalid` (400) | manifest tidak valid; semua masalah ada di `Problems` |
| `ErrUnauthenticated` | `unauthenticated` (401) | tanpa sertifikat client yang sah |
| `ErrForbidden` | `forbidden` (403) | deployer memanggil `ListNodes`, atau Box di luar izinnya |
| `ErrNotFound` | `not_found` (404) | Box, workload, atau operasi tidak ada |
| `ErrConflict` | `conflict` (409) | operasi lain sedang berjalan pada Box, atau key dipakai ulang untuk request lain |
| `ErrIncompatible` | `incompatible_version` (409) | versi tidak kompatibel |

Kegagalan menjangkau API bertipe `*sdk.TransportError`, dikembalikan setelah retry habis.
