# Vault External Secret Operator

This plugin runs as a system Box with its own executable and OCI image. One
installation manages Secrets for one target Box. `kt setup monitoring` still
uses Kontiner's built-in installer.

## Prepare the plugin package

Build from the repository root and push the image to a registry the workers
can read.

```sh
docker build -f plugins/external-secret-operator-vault/Containerfile \
  -t registry.example.net/kontiner/external-secret-operator-vault:v0.1.0 .
docker push registry.example.net/kontiner/external-secret-operator-vault:v0.1.0
```

Copy the digest from the push output, then create a descriptor for that image.
Use the descriptor and manifest template from a release source you trust.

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

To use a package from another location, pass `--descriptor PATH`. The manifest
template must be in the same directory as the descriptor. For an installation
pinned with `--version VERSION`, the default descriptor location is
`kontiner/plugins/external-secret-operator-vault/VERSION.json` in the user's
config directory.

## Connect the target Box

List an `ExternalSecret` as a member of the `notes` Box. The operator reads
every key from `kv/kontiner/notes/db`.

```yaml
apiVersion: kontiner.io/v1alpha1
kind: ExternalSecret
metadata:
  name: notes-config
spec:
  vaultPath: db
```

A workload in the same Box can receive every key as env.

```yaml
secretEnvFrom:
  - ref: notes-config
```

Use key names that are valid env names, for example `DB_PASSWORD`. The worker
passes env through an anonymous pipe, and it takes effect when the instance is
created. Use a statically built `kt`. For rotation without recreating, choose
a file projection through `secrets:` with `ref: notes-config` and
`mountPath: /run/secrets/notes`.

### Plain-text configuration: ExternalConfig

Non-secret configuration can live in Vault too. List an `ExternalConfig`
member. The operator copies every string field of
`kv/kontiner/notes/VAULTPATH` into the Box Config of the same name, and each
field becomes a key. The read policy below already covers it.

```yaml
apiVersion: kontiner.io/v1alpha1
kind: ExternalConfig
metadata:
  name: notes-settings
spec:
  vaultPath: settings     # kv/kontiner/notes/settings; defaults to the name
```

Workloads use it like any Config, with `configs:` (files) or `configEnvFrom:`
(env). A new Vault version rolls them out. `kt config get notes
notes-settings` shows the values. `kt config set` and `kt config edit` refuse
to change it: edit it in Vault. A workload may reference the Config before the
first sync. It then starts without it, and the first sync rolls it out.

Use a Kontiner operator and an HTTPS master address reachable from instances.
Add `--vault-ca vault-ca.pem` if Vault uses a private CA.

```sh
kt setup external-secret-operator-vault --box notes \
  --vault-addr https://vault.internal:8200 --vault-mount kv \
  --api-url https://master.internal:9433 --print
```

Take the plugin Box name from the manifest output. A new installation for the
`notes` Box uses `plugin-vault-notes`. A hashed name is used if the combined
name exceeds the 63-character limit. In Vault, enable cert auth on the `cert`
mount. Create a role named after the plugin Box, with the Kontiner cluster CA
as the trusted issuer and `allowed_common_names` matching exactly
`box:PLUGIN-BOX-NAME`. Grant only the KV v2 read policy below and a short token
TTL. Vault uses Kontiner's `ca.crt` to verify the client identity. The Vault CA
passed through `--vault-ca` is used to verify the Vault server.

```hcl
path "kv/data/kontiner/notes/*" {
  capabilities = ["read"]
}
```

Run the command again without `--print` to install the plugin. Use
`kt get es --box notes` to see the declarations and relative Vault paths. Once a
sync succeeds, `kt get secret --box notes` shows the `notes-config` metadata.
Workloads with `secretEnvFrom` receive env at startup. When a sync changes the
Secret, Kontiner rolls out the workloads that use it, so they read the latest
version. Older setups with `--bindings` still run during
migration; ExternalSecret declarations take precedence.

Rerunning setup with the same descriptor and inputs keeps the workload
revision. To upgrade, replace the descriptor with the new version and digest,
then run setup again. If the old operator Box uses a hashed name, pass
`--legacy-name` to the setup command and to `--print` to keep the old identity
and Vault role. To migrate to the new name, prepare a Vault role for the
identity that `--print` shows without that flag, delete the old operator Box
after confirming its name, then run setup without `--legacy-name`. Application
Boxes and stored Secrets keep working during the move.

When reading Vault fails, the plugin keeps the last version and retries. To
revoke a Secret that was deleted in Vault, an operator can run
`kt secret delete notes notes-config`.

The master stores values encrypted. Control plane backups contain ciphertext.
Keep `master/secrets.key` separately, together with the master key backup.
Every master sharing a store must use the same Secret key.

## Local testing

For a single-machine demo with a Kontiner master and worker, install `vault`,
Docker, `jq`, and `openssl`, then run from the repository root:

```sh
VAULT_DEMO=1 scripts/setup-demo.sh up
# If the demo master and worker are already running:
scripts/setup-demo.sh vault
```

The demo runs a Vault dev server with TLS on the `kontiner0` bridge, builds the
operator image and imports it into the worker cache, then installs the operator
through `kt setup`. The dev root token is only used by the script for
provisioning. The operator gets a temporary token through cert auth. The
[example](../../scripts/samples/vault-demo.yaml) workload becomes ready only
after both env values from Vault are read. `scripts/setup-demo.sh down` stops
the Vault dev server, and the in-memory Vault data is filled again on the next
demo.

```sh
KONTINER_VAULT_TEST=1 go test -v ./plugins/external-secret-operator-vault
```

This test uses the `vault` binary to run a temporary Vault dev server with TLS
on loopback. It covers cert auth, rejecting other identities and paths, value
rotation, a wrong Vault CA, and Vault being unavailable.
