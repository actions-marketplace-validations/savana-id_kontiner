# Lab deployment

This guide sets up a lab cluster with one master, one system worker on the
master host, three Btrfs worker nodes, one ingress, and the observability Box.
The same topology is used for the [failure tests](testing.md).

## Topology

| Host | Role | Notes |
| --- | --- | --- |
| `master-1` | API, controllers, etcd, system worker | The `kontiner-control-plane.target` bundle with `master-worker-node` |
| `w1`, `w2`, `w3` | Worker nodes | Btrfs for `/var/lib/kontiner`, cgroup v2 |
| `ing-1` | Ingress worker (NGINX) | Can be combined with a worker node in a small lab |

Decide these before you start: the private subnet and domain (for example
`kontiner.internal`), the lab's public domain (for example `lab.example`), an
off-node backup location, and floating IP support.

## 1. Prepare the hosts

Install systemd, cgroup v2, `runc`, `btrfs-progs`, and networking tools. The
system worker's data directory is `/var/lib/kontiner-system-worker`, while
worker nodes use `/var/lib/kontiner`. Both must be on Btrfs; without a Btrfs
disk, the installer creates a 30G Btrfs image automatically (enough for this
lab). Use the same release tag on every host for the initial install. The
installer runs a preflight before it installs the services. [Worker prerequisites](setup-worker.md#prerequisites)

## 2. Bootstrap the master

On `master-1`, run the [master installer](setup-master.md#install-the-master).
The address defaults to the host's private IPv4; use `--address 10.0.0.5` if
the host has several private addresses. The installer starts the API and
embedded etcd, registers `master-worker-node`, sets up a `kt` context, and
prints a ready-to-copy command for installing worker nodes. Keep a private
backup of the CA in `/var/lib/kontiner-master/master/pki`.

## 3. Join the workers

Run the worker command printed by the master on `w1`. For `w2` and `w3`,
create a new token on the master, then run the same command with that token
([worker node installer](setup-worker.md#install-a-worker-node)). The node name
defaults to the hostname; use `--name` if needed.

```sh
sudo -u kontiner-master kt node token create --ttl 1h --data-dir /var/lib/kontiner-master
kt get nodes
```

Each worker creates its own private key. Only the CSR is sent, and the key
never leaves the worker. The master rejects workers with an incompatible
version before the token is used. The identity is stored in
`/var/lib/kontiner/pki/current`.

## 4. Infrastructure as Boxes

Deploy these in order and wait for each to be ready:

1. Loki (logs), then the [observability Box](../examples/observability/README.md)
   (Prometheus and Grafana). Build the Grafana image on a machine that can
   reach grafana.com, because the datasource plugins are installed at build time.
2. The NGINX ingress on `ing-1` with a TLS pair from a Kontiner Secret. If the lab uses Vault, install the plugin and wait for the Secret to sync before enabling the Ingress.

Verify: in Grafana, the dashboards are in the **Kontiner** folder. The cluster
panel shows the system worker and all three worker nodes. If every scrape
target is healthy, the "Target scrape turun" (scrape targets down) panel
reads 0.

## 5. Test workloads

Deploy the example `notes` Box from [DESIGN.md](../DESIGN.md) (Volume,
Workload, Service, Ingress), then open `https://notes.lab.example/`. Add a
stateless `web` workload with `resources.requests.cpu` to test the HPA (it
scales between 1 and 2 replicas by default); load it and watch
`kontiner_hpa_replicas`.

## 6. Before you use it

- Schedule backups of etcd, Vault, and the registry, and test a restore once.
- Note the certificate expiry dates and plan the
  [rotation](certificates.md).
- Run the [failure tests](testing.md) and record the results.
