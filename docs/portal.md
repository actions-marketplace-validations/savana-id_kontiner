# Kontiner Portal

[Kontiner Portal](https://github.com/savana-id/kontiner-portal) is an optional web interface for one cluster. It runs as the system Box `portal` (operators only), on `master-worker-node` if the cluster has one, and is served over HTTPS through Traefik.

## Install

Set up [Traefik](networking.md#installing-traefik) first, and point the DNS of the host at the worker that runs it. Then, with an operator identity:

```sh
kt setup portal --host portal.lab.example --allow-from 10.0.0.0/8
```

Open the address that it prints and sign in as `admin`. On a terminal the command also shows the first password; elsewhere, such as in CI, it prints the `kt exec` command that reads it, so that the password reaches no log. The portal asks for a new one at the first sign-in.

| Flag | Meaning |
|---|---|
| `--host` | Host name of the portal. Needed for the first install |
| `--allow-from` | Range of client addresses that may use the portal. Repeatable, and needed for the first install |
| `--tls-ref` | Secret of the Box with `tls.crt` and `tls.key` for the host (default `portal-tls`; [self-signed](networking.md#ingress-public-and-tls) while it is missing) |
| `--master-url` | API address that instances can reach (default: the context's server, unless it is loopback) |
| `--volume` | Volume with the users and the activity log (default `portal-data`) |
| `--image` | Another image, for example from your own registry. Pass it on every run |
| `--print` | Print the manifest and change nothing |

**Use the portal on a private network or VPN only.** The address ranges are checked by the portal, from the address that Traefik saw. They do not replace a firewall, and the portal has no second factor.

## What the portal may do

The portal acts on the cluster as the **operator** `portal`, and limits its own users by itself. The master issues the certificate straight into the Box's Secret `identity`; the command never sees the key. Anyone who can read that Secret on the worker, or run commands in the instance, is an operator.

It does not get access to metrics. For the resource history, share Prometheus with it yourself. **Every instance in the Box can then read the metrics of all Boxes**, so keep everything else out of the Box `portal`:

```sh
kt setup monitoring --share-prometheus portal   # "" takes it back; neither restarts the portal
```

## Run it again

It is safe to run `kt setup portal` again. It keeps the settings that you do not pass, the volume with the users and the activity log, and the certificate. If nothing changed, nothing restarts. It also:

- upgrades the portal to the version that this `kt` installs. An older `kt` refuses to take a newer portal back;
- replaces the certificate if it expires within 60 days, was revoked, or belongs to another CA. A certificate is valid for a year, so run the command at least every 10 months.

If you ran the portal from a manifest of your own before, the Box `portal` is now a system Box: a deployer can no longer change it, and new instances run on `master-worker-node` if the cluster has one. **Its volume does not move by itself**: move or restore `portal-data` to that node first. Pass `--host` and `--allow-from` on the first run.

## Back up and restore

[`kt backup`](backup.md) on the node that runs the portal includes `portal-data`. A restore makes a new volume, and the portal then switches to it. On the node that will run the portal:

```sh
kt backup restore portal-data --as portal-data-2 --identity kontiner-backup.key   # as root
```

Then, with an operator identity, `kt setup portal --volume portal-data-2`. Users, passwords, and the activity log are those of the backup. The old volume stays, so `--volume portal-data` goes back. If the Box was deleted, also pass `--host` and `--allow-from`.

## Remove

```sh
kt setup monitoring --share-prometheus ""           # if you shared it
kt delete box portal                                # keeps the volume portal-data
kt secret delete portal identity
sudo kt master user revoke portal --data-dir DIR    # on the master
```
