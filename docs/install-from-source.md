# Install from source (manual)

This guide installs Kontiner step by step from a repository checkout, without
`install.sh`. The result is the same as with the installer: the master and
system worker under `kontiner-control-plane.target`, worker nodes under
`kontiner-worker.service`, and a CLI with a ready-to-use context. Use this
guide to build from a specific commit, to audit every step, or for hosts
without access to GitHub Releases. For the fast path, see the [Quick start](../README.md#quick-start).

The examples below use:

| Value | Example |
| --- | --- |
| Master private IPv4 | `10.0.0.5` |
| API port | `9433` |
| Master data | `/var/lib/kontiner-master` |
| System worker data (master) | `/var/lib/kontiner-system-worker` |
| Worker node data | `/var/lib/kontiner` |

## 1. Prepare the hosts (every host)

Kontiner needs Linux amd64/arm64 with systemd and cgroup v2. Install the
runtime dependencies. For Debian/Ubuntu:

```sh
sudo apt-get update
sudo apt-get install -y git make runc btrfs-progs iproute2 nftables util-linux
```

Enable IPv4 forwarding for the instance network:

```sh
echo 'net.ipv4.ip_forward=1' | sudo tee /etc/sysctl.d/99-kontiner.conf
sudo sysctl --system
```

If ufw is active, add the rules from [Host firewall](networking.md#host-firewall)
(the installer does this for you; here it is a manual step).

To build, install [Go 1.26 or newer](https://go.dev/dl/) and GNU Make on the
build machine. The build machine may differ from the target hosts; just copy
the built `kt` binary.

## 2. Build `kt`

```sh
git clone https://github.com/savana-id/kontiner.git
cd kontiner
git checkout vX.Y.Z          # optional: a specific tag or commit
make build                   # produces bin/kt (static, CGO_ENABLED=0)
sudo install -m 0755 bin/kt /usr/local/bin/kt
kt version
```

The systemd units expect the binary at `/usr/local/bin/kt`. Use a binary from
the same commit on the master and every worker; a worker must never be newer
than the master. To cross-build, run `GOARCH=arm64 make build`.

## 3. Prepare the Btrfs data directory (master and workers)

Kontiner volumes are Btrfs subvolumes, so the worker data directory must be on
Btrfs. On the master, the directory is `/var/lib/kontiner-system-worker`; on a
worker node, `/var/lib/kontiner`. Replace `DIR` below to match the host.

**Option A, a Btrfs disk or partition (production).** Check the device name
with `lsblk -f` before formatting. `mkfs.btrfs` erases the device.

```sh
DIR=/var/lib/kontiner
sudo mkfs.btrfs /dev/sdb1
sudo mkdir -p "$DIR"
echo "UUID=$(sudo blkid -s UUID -o value /dev/sdb1) $DIR btrfs defaults 0 0" | sudo tee -a /etc/fstab
sudo mount "$DIR"
```

**Option B, an image file (lab, single host).** The same as what the installer
creates: a sparse file mounted through a loop device.

```sh
DIR=/var/lib/kontiner
sudo mkdir -p "$DIR"                      # must be empty
sudo truncate -s 30G "$DIR.img"
sudo chmod 0600 "$DIR.img"
sudo mkfs.btrfs -q "$DIR.img"
echo "$DIR.img $DIR btrfs loop,nofail 0 0" | sudo tee -a /etc/fstab
sudo systemctl daemon-reload
sudo mount "$DIR"
```

Check the result, then run the preflight:

```sh
findmnt "$DIR"                                 # FSTYPE must be btrfs
sudo kt worker preflight --data-dir "$DIR"     # every line must be PASS
```

## 4. Master

### 4.1 Service account and units

```sh
getent passwd kontiner-master >/dev/null || \
  sudo useradd --system --user-group --no-create-home --shell /usr/sbin/nologin kontiner-master
sudo install -m 0644 examples/systemd/kontiner-master.service \
  examples/systemd/kontiner-master-worker.service \
  examples/systemd/kontiner-control-plane.target /etc/systemd/system/
sudo install -d -m 0755 /etc/kontiner
```

systemd prepares `/var/lib/kontiner-master` (owned by `kontiner-master`, 0700),
and `kt master serve` initializes the CA and etcd on first start.

### 4.2 Configuration

By default the unit only listens on loopback. Write the address workers and
clients use. `KONTINER_MASTER_LISTEN` is the bind address, and
`KONTINER_MASTER_ADVERTISE` is the list of names/IPs in the API certificate
(add DNS names if you have them):

```sh
sudo tee /etc/kontiner/master.env >/dev/null <<'EOF'
KONTINER_MASTER_LISTEN=10.0.0.5:9433
KONTINER_MASTER_ADVERTISE=10.0.0.5,kontiner.lab.example
EOF
sudo tee /etc/kontiner/master-worker.env >/dev/null <<'EOF'
KONTINER_SYSTEM_WORKER_DATA_DIR=/var/lib/kontiner-system-worker
KONTINER_SYSTEM_WORKER_SERVER=https://10.0.0.5:9433
KONTINER_SYSTEM_WORKER_ADVERTISE=10.0.0.5
EOF
```

If the system worker's data lives in another directory, change
`KONTINER_SYSTEM_WORKER_DATA_DIR` and add a mount dependency:

```sh
sudo mkdir -p /etc/systemd/system/kontiner-master-worker.service.d
printf '[Unit]\nRequiresMountsFor=\nRequiresMountsFor=%s\n' /mnt/btrfs/kontiner-system-worker | \
  sudo tee /etc/systemd/system/kontiner-master-worker.service.d/20-kontiner-data-dir.conf
```

Other master options, such as the public listener, external etcd, or
`--controller-workers`, go in `KONTINER_MASTER_EXTRA_ARGS` in `master.env`.

### 4.3 Start it

```sh
sudo systemctl daemon-reload
sudo systemctl enable --now kontiner-control-plane.target
systemctl status kontiner-master kontiner-master-worker --no-pager
sudo journalctl -u kontiner-master -u kontiner-master-worker -n 50 --no-pager
```

`kontiner-master-worker` joins automatically as `master-worker-node` with the
local CA, without a token. The scheduler reserves that node for system Boxes.

### 4.4 Admin credentials and context

Create an operator identity for your user, then add a context:

```sh
sudo kt master user create admin --role operator \
  --data-dir /var/lib/kontiner-master --out ~/.kontiner/credentials/master
sudo chown -R "$USER" ~/.kontiner
chmod 0700 ~/.kontiner ~/.kontiner/credentials ~/.kontiner/credentials/master
kt context add master --server https://10.0.0.5:9433 \
  --credentials ~/.kontiner/credentials/master --use
kt get nodes          # master-worker-node: Ready
```

### 4.5 Tokens for worker nodes

```sh
sudo -u kontiner-master kt node token create --ttl 1h --data-dir /var/lib/kontiner-master
```

The output contains a one-time token and the CA fingerprint (`sha256:...`).
Create one token per worker.

## 5. Worker node

On each worker host, complete steps 1 to 3 (dependencies, a `kt` binary of the
master's version, and `/var/lib/kontiner` on Btrfs with a passing preflight).

### 5.1 Join

```sh
sudo env KONTINER_JOIN_TOKEN=TOKEN kt node join \
  --data-dir /var/lib/kontiner \
  --server https://10.0.0.5:9433 \
  --ca-sha256 sha256:CA_FINGERPRINT \
  --name worker-a
```

The worker creates its own private key and only sends a CSR. The identity is
stored in `/var/lib/kontiner/pki/current` and the master address in
`/var/lib/kontiner/cluster.json`. `--name` is optional (default: the hostname).
The full rules are in [Enrollment details](setup-worker.md#enrollment-details).

### 5.2 Unit and configuration

```sh
sudo install -m 0644 examples/systemd/kontiner-worker.service /etc/systemd/system/
sudo install -d -m 0755 /etc/kontiner
sudo tee /etc/kontiner/worker.env >/dev/null <<'EOF'
KONTINER_WORKER_DATA_DIR=/var/lib/kontiner
EOF
sudo systemctl daemon-reload
sudo systemctl enable --now kontiner-worker
sudo journalctl -u kontiner-worker -n 50 --no-pager
```

Optional variables in `worker.env`: `KONTINER_WORKER_ADVERTISE` (default: the
local IP used to reach the master) and `KONTINER_WORKER_METRICS_LISTEN` (for
example `10.0.0.12:9108`). For another data directory, change
`KONTINER_WORKER_DATA_DIR` and add a `RequiresMountsFor=` drop-in as in step
4.2, for `kontiner-worker.service`.

### 5.3 Verify

From the master:

```sh
kt get nodes          # worker-a: Ready after the first heartbeat
```

## 6. The CLI on another machine

Build or copy `kt` to the operator's machine (no root needed), then get
credentials from the master:

```sh
# on the master
sudo kt master user create alice --role operator --data-dir /var/lib/kontiner-master --out ./alice
sudo chown -R "$USER" ./alice
# on the operator's machine, after copying ./alice
install -D -m 0755 bin/kt ~/.local/bin/kt
kt context add master --server https://10.0.0.5:9433 --credentials ./alice --use
kt get nodes
```

`kt context add` stores the absolute path of the credentials directory, so put
that directory somewhere permanent (for example `~/.kontiner/credentials/master`)
before adding the context.

## 7. Upgrading from source

Upgrade the master first, then the workers one at a time ([rolling upgrades](upgrade.md)):

```sh
git pull && git checkout vX.Y.Z
make build
sudo install -m 0755 bin/kt /usr/local/bin/kt
sudo systemctl restart kontiner-control-plane.target   # on the master
sudo systemctl restart kontiner-worker                 # on each worker, after kt node drain
```

If the units in `examples/systemd/` changed, copy them again and run
`sudo systemctl daemon-reload` before restarting.

## 8. Removing it

From the same checkout, `sudo sh uninstall.sh` stops the services and removes
the units and binary; `--purge` also deletes data. See
[Uninstall](../README.md#uninstall).
