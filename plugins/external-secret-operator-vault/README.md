# External Secret Operator Vault

Plugin ini berjalan sebagai Box sistem dengan executable dan image OCI sendiri.
Satu instalasi mengelola Secret untuk satu Box tujuan. `kt setup monitoring`
tetap memakai installer bawaan Kontiner.

## Siapkan paket plugin

Build dari root repositori dan push image ke registry yang dapat dibaca worker.

```sh
docker build -f plugins/external-secret-operator-vault/Containerfile \
  -t registry.example.net/kontiner/external-secret-operator-vault:v0.1.0 .
docker push registry.example.net/kontiner/external-secret-operator-vault:v0.1.0
```

Salin digest dari hasil push, lalu buat descriptor untuk image tersebut.
Gunakan descriptor dan template manifest dari sumber rilis yang Anda percayai.

```sh
package=plugins/external-secret-operator-vault
digest=sha256:REPLACE_WITH_PUSH_DIGEST
image=registry.example.net/kontiner/external-secret-operator-vault@$digest
mkdir -p "${XDG_CONFIG_HOME:-$HOME/.config}/kontiner/plugins"
target="${XDG_CONFIG_HOME:-$HOME/.config}/kontiner/plugins"
jq --arg image "$image" '.image = $image' "$package/descriptor.json" \
  > "$target/external-secret-operator-vault.json"
cp "$package/manifest.yaml.tmpl" "$target/"
```

Untuk memakai paket dari lokasi lain, berikan `--descriptor PATH`. Template
manifest harus berada di direktori yang sama dengan descriptor. Untuk instalasi
yang dipin dengan `--version VERSION`, lokasi default descriptor adalah
`kontiner/plugins/external-secret-operator-vault/VERSION.json` di direktori
konfigurasi pengguna.

## Hubungkan Box tujuan

Daftarkan `ExternalSecret` sebagai anggota Box `notes`. Operator membaca
semua key dari `kv/kontiner/notes/db`.

```yaml
apiVersion: kontiner.io/v1alpha1
kind: ExternalSecret
metadata:
  name: notes-config
spec:
  vaultPath: db
```

Workload di Box yang sama dapat menerima seluruh key sebagai env.

```yaml
secretEnvFrom:
  - ref: notes-config
```

Gunakan nama key yang sah sebagai nama env, misalnya `DB_PASSWORD`. Env
dikirim lewat pipe anonim oleh worker dan berlaku saat instance dibuat.
Gunakan `kt` yang dibangun statis. Untuk rotasi tanpa recreate, pilih
proyeksi file melalui `secrets:` dengan `ref: notes-config` dan
`mountPath: /run/secrets/notes`.

Gunakan operator Kontiner dan alamat HTTPS master yang bisa dijangkau dari
instance. Tambahkan `--vault-ca vault-ca.pem` bila Vault menggunakan CA privat.

```sh
kt setup external-secret-operator-vault --box notes \
  --vault-addr https://vault.internal:8200 --vault-mount kv \
  --api-url https://master.internal:9433 --print
```

Ambil nama Box plugin dari output manifest. Instalasi baru untuk Box `notes`
memakai `plugin-vault-notes`. Nama hash dipakai jika nama gabungan melebihi
batas 63 karakter. Di Vault, aktifkan cert auth pada
mount `cert`. Buat role dengan nama Box plugin, CA cluster Kontiner sebagai
penerbit tepercaya, dan `allowed_common_names` yang cocok persis dengan
`box:NAMA-BOX-PLUGIN`. Berikan hanya policy baca KV v2 di bawah ini dan TTL token
singkat. `ca.crt` Kontiner dipakai oleh Vault untuk memverifikasi identitas
klien. CA Vault yang diteruskan lewat `--vault-ca` dipakai untuk memverifikasi
server Vault.

```hcl
path "kv/data/kontiner/notes/*" {
  capabilities = ["read"]
}
```

Jalankan kembali perintah tanpa `--print` untuk memasang plugin. Pakai
`kt get es --box notes` untuk melihat deklarasi dan path relatif Vault. Setelah
sinkronisasi berhasil, `kt get secret --box notes` menampilkan metadata
`notes-config`. Workload dengan `secretEnvFrom` menerima env saat startup. Recreate
instance untuk membaca versi terbaru. Setup lama dengan `--bindings` tetap
dapat dijalankan saat migrasi; deklarasi ExternalSecret diutamakan.

Menjalankan setup kembali dengan descriptor dan input yang sama mempertahankan
revisi workload. Untuk upgrade, ganti descriptor dengan versi dan digest baru
lalu jalankan setup kembali. Jika Box operator lama memakai nama hash, gunakan
`--legacy-name` pada perintah setup dan `--print` untuk mempertahankan identitas
dan role Vault lama. Untuk migrasi ke nama baru, siapkan role Vault untuk
identitas yang ditampilkan `--print` tanpa flag itu, hapus Box operator lama
setelah memastikan namanya, lalu jalankan setup tanpa `--legacy-name`. Box
aplikasi dan Secret yang tersimpan tetap bisa dipakai selama perpindahan.

Saat membaca Vault gagal, plugin mempertahankan
versi terakhir dan mencoba ulang. Untuk mencabut Secret yang sudah dihapus di
Vault, operator dapat menjalankan `kt secret delete notes notes-config`.

Master menyimpan nilai dalam bentuk terenkripsi. Backup control plane memuat
ciphertext. Simpan `master/secrets.key` terpisah bersama backup kunci master.
Semua master yang berbagi store harus memakai kunci Secret yang sama.

## Uji lokal

Untuk demo satu mesin dengan master dan worker Kontiner, siapkan `vault`, Docker,
`jq`, dan `openssl`, lalu jalankan dari root repositori:

```sh
VAULT_DEMO=1 scripts/setup-demo.sh up
# Jika master dan worker demo sudah berjalan:
scripts/setup-demo.sh vault
```

Demo menjalankan Vault dev TLS pada bridge `kontiner0`, membangun dan mengimpor
image operator ke cache worker, lalu memasang operator lewat `kt setup`. Root
token dev hanya dipakai skrip untuk provisioning. Operator mendapat token
sementara lewat cert auth. Workload [contoh](../../scripts/samples/vault-demo.yaml)
baru siap setelah kedua env dari Vault terbaca. `scripts/setup-demo.sh down`
menghentikan Vault dev dan data Vault in-memory diisi ulang saat demo berikutnya.

```sh
KONTINER_VAULT_TEST=1 go test -v ./plugins/external-secret-operator-vault
```

Uji ini memakai binary `vault` untuk menjalankan Vault dev TLS sementara di
loopback. Uji mencakup cert auth, penolakan identitas dan path lain, rotasi nilai,
CA Vault yang salah, dan Vault tidak tersedia.
