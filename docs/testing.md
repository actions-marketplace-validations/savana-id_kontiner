# Lab failure tests (KON-4.9)

The four scenarios below follow the failure table in [DESIGN.md](../DESIGN.md).
The logic of each scenario is tested without hosts in `internal/scenario`
(`go test ./internal/scenario`). The lab tests below are still required before
KON-4.9 counts as done, because they prove behavior that only shows up with
real runc, NGINX, etcd, and networking.

## Prerequisites

- One master and three joined Btrfs workers (`w1`, `w2`, `w3`), one ingress
  worker, and the observability Box (Prometheus, Loki, Grafana).
- A stateless `web` workload with 4 replicas, readiness `/ready`, and a Service
  and Ingress `notes.lab.example`.
- A stateful `db` workload with the volume `db-data`.
- An HTTP load generator outside the cluster, for example
  `hey -z 10m -c 50 https://notes.lab.example/`.
- Record every step: time, command, operation ID, and result. Keep the load
  generator's logs to see errors and latency.

## 1. Load balancing

1. Run load for 10 minutes. In Grafana (the Service, Ingress, and NGINX
   dashboard), check that requests spread across all four backends with no 5xx.
2. `kt get instances --box web`: replicas are spread out, no more than 2 per
   worker.
3. Make one replica fail readiness, for example with an application debug
   endpoint or by blocking its port. Within one probe cycle, that backend
   leaves the upstream (`nginx -T` on the ingress worker) and client errors stop
   growing once it has left.
4. Stop every replica: the Ingress answers 503, not a timeout.

**Passes if** no request reaches a non-ready backend after one probe cycle,
and 503 appears when there are no backends.

## 2. Lost worker and recovery

1. While load is running, cut `w2`'s network (`ip link set <if> down` or block
   it in the firewall). Do not power it off.
2. After the heartbeat limit, `kt get nodes` shows `w2` fenced. The `web`
   replicas on `w2` are replaced on other workers and `w2`'s routes are
   removed from NGINX.
3. During the partition, check that the instances on `w2` keep running
   locally, but that the `w2` agent is rejected when it calls the API with its
   old token.
4. Restore the network. `w2` gets no placements until proof of stop is given
   (`stop`, `power`, or `storage`) and the operator runs uncordon.
5. Repeat with the worker that holds `db-data`: the volume must not be mounted
   writable on another worker before the proof of stop covers that volume.

**Passes if** client errors only happen during the detection window, there
are never two writers of `db-data`, and `w2` comes back cordoned.

## 3. Disk pressure

1. On `w1`, fill the data filesystem until it is below the threshold (default:
   the larger of 5 GiB or 5% of capacity), for example with
   `fallocate -l <size> /var/lib/kontiner/fill`.
2. `kt get nodes` and the "Worker tekanan disk" (workers under disk pressure)
   panel show pressure on `w1`. Scale `web` up: new replicas are not placed on
   `w1`. Moving a volume to `w1` is rejected with a disk pressure reason.
3. Check that cached images no instance refers to and logs of deleted
   instances are cleaned up. Active volumes, images of running instances, and
   backups within retention are kept.
4. Delete the filler file. The pressure clears once free space passes the
   threshold plus a 10% margin, and `w1` accepts placements again.

**Passes if** there is no new placement or staging on `w1` during the
pressure, and no active data is deleted.

## 4. Lost control plane

1. While load is running, stop the master API and etcd containers.
2. Instances keep serving and NGINX keeps using the last routes. Client errors
   do not grow. `kt apply` fails clearly instead of hanging.
3. While the master is down, kill one `web` replica. NGINX marks it failed
   through passive detection and the load moves to the other replicas.
4. Restore etcd from the latest snapshot onto a new volume (see
   [master setup](setup-master.md)), then start the API again.
5. Nodes, workloads, cordons, and volume ownership return to the snapshot's
   state. The control plane epoch goes up, worker reports for the old
   generation are rejected, and assignments become consistent again with no
   duplicate replicas.

**Passes if** traffic to healthy backends is not interrupted while the master
is down, and the state after the restore is consistent.

## Results

Write the result of each scenario (pass or fail, evidence, operation IDs,
links to Grafana panels) in `need-review.md` under the KON-4.9 entry.
