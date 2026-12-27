# Certificates and rotation

**Status**: Issuance, renewal, and atomic storage are implemented and tested
(`internal/ca`, `internal/master`, `internal/worker`). The API endpoint and
the agent's automatic renewal loop wait on the master API (KON-2.2).

## Certificate types

| Certificate | Issued by | Validity | Location |
| --- | --- | --- | --- |
| Cluster CA | `kt master init` | 10 years | `master/pki/ca.crt`, `ca.key` |
| Worker identity (mTLS client) | The master, from the worker's CSR | 1 year | `pki/current/worker.crt`, `worker.key` on the worker |
| API server | Cluster CA | 1 year | master |
| Public ingress TLS | External issuer | Per issuer | Kontiner Secret, rendered to `/run/kontiner/ingress/<host>/` |

## Worker identity rotation (automatic)

A worker renews its own certificate after two thirds of its validity, around
month 8 of a 1-year certificate. The remaining third leaves room for retries
if the master is unavailable.

1. The worker creates a new key and a CSR with the same node name.
2. The worker authenticates with the old certificate over mTLS and sends the CSR.
3. The master issues a new certificate only if:
   - the old certificate is signed by the cluster CA, is a client certificate,
     and is still valid;
   - the name in the CSR matches the authenticated identity, so a worker
     cannot request another worker's identity;
   - the key in the CSR differs from the old key, so every renewal also
     rotates the key;
   - the node is still registered and **not fenced**. A fenced worker cannot
     renew its credentials and must first be unfenced with proof that it
     stopped.
4. The worker writes the key, certificate, and CA as a new generation
   `pki/gen-<n>/` (fsync), then moves the `pki/current` symlink with a single
   atomic rename. A crash midway always leaves a complete old or new pair,
   never a new key with an old certificate. The previous generation is kept
   for rollback.

Watch the `kontiner_worker_certificate_expiry_timestamp_seconds` metric (the
"Sisa masa sertifikat worker" panel on the cluster dashboard). Alert when less
than 60 days remain, because that means automatic renewal keeps failing:
`kontiner_worker_certificate_expiry_timestamp_seconds - time() < 60 * 86400`.

## Workers with an expired certificate

Renewal requires a certificate that is still valid. A worker that stays
disconnected from the master until its certificate runs out (for example, a
host that was powered off from before its renewal date until past expiry) must
be enrolled again:

1. `kt node cordon <node>`, and drain it if it still has instances.
2. Remove the node from the registry, issue a new token
   (`kt node token create` ✅), and join again.

## API server certificate rotation

The master renews its own API certificates, private and public, after two
thirds of their lifetime. It checks when it starts and, while it runs, at most
once an hour when a client connects, so no restart is needed. Workers verify
the certificate through the CA, so nothing changes on the workers. If a renewal
fails, the master logs `api: server certificate not renewed`, keeps the current
certificate, and tries again an hour later.

The master also reissues its API certificate on restart when the names in
`KONTINER_MASTER_ADVERTISE` (`--advertise` in the installer) are not all
covered by the current certificate.

## Cluster CA rotation

The CA is valid for 10 years. Rotating it needs a transition period in which
two CAs are trusted at once. The mechanism is **not implemented yet**. The
planned procedure:

1. Create a new CA. Distribute a trust bundle containing the old and new CAs to
   the master and every worker.
2. Issue the API server certificate from the new CA.
3. Let each worker renew its identity against the new CA, or force a renewal
   per node.
4. Once every identity comes from the new CA, remove the old CA from the bundle.

Start no later than one year before the CA expires. If the CA key leaks,
treat every worker identity as untrusted: create a new CA and rejoin every
worker.

## Public ingress TLS

The ingress agent watches certificates from Kontiner Secrets. For a Vault
source, write the certificate and key pair as a single new version, then wait
for the plugin to sync it. The ingress validates the pair and runs
`nginx -t` before reloading. If validation fails, the old configuration stays
active. See [networking](networking.md).
