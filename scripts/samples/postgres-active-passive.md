# PostgreSQL active/passive example

The [manifest](postgres-active-passive.yaml) runs PostgreSQL 17 in the Box
`postgres-ha`. `pg-primary` accepts writes. `pg-standby` copies the initial
data with `pg_basebackup`, then uses asynchronous streaming replication. Each
workload has its own persistent volume. Both workloads talk over the Box
network; database access from outside the Box has to be configured separately. [PostgreSQL streaming replication](https://www.postgresql.org/docs/17/warm-standby.html)

## Setup

For a single-host demo, set it up and test writes and reads in one go:

```sh
POSTGRES=1 scripts/setup-demo.sh
# If the demo master and worker are already running:
scripts/setup-demo.sh postgres
```

The script creates the Secret and installs the Box on the first install. On
later runs, it uses the existing Box and repeats the write/read test if
`pg-primary` is still active. If the old primary has been set to zero replicas
after a failover, the script shows the instance status and skips the test.
For a manual setup or two workers, continue with the steps below.

On the first install, the test writes one row `hello-from-primary` to the
table `public.kontiner_replication_demo` on the primary. The script then reads
the row with the same ID on the standby, while checking that the standby is
still in recovery. To repeat the test before a failover, run:

```sh
scripts/setup-demo.sh postgres-check
```

Each test shows the SQL and both instances' results in the terminal and records
them in `${DEMO_DIR:-$HOME/kontiner-demo}/postgres-check.log`. The log shows the
`SELECT` query once even if the standby needs a few attempts to catch up with
the primary. If the standby still cannot read the row after 60 seconds, the
script reports a failure and the row stays on the primary.

To test losing a worker, prepare two workers and place the volumes on
different nodes before the apply. Replace the worker names to match
`kt get nodes`. On a manual single-host setup, skip these two commands. Both
workloads still use separate volumes on the same host.

```sh
kt volume create pg-primary-data --node worker-a --wait
kt volume create pg-standby-data --node worker-b --wait
```

The replication rule in the manifest uses Kontiner's standard CIDR `10.88.0.0/16`.
Adjust the `host replication` line if the cluster uses another CIDR.

For the first install, create two passwords and store them as a Box Secret.
Run this block once, for two new volumes. Keep the credentials in a secret
store if clients will use them. Changing the Secret's contents after bootstrap
does not change the passwords of PostgreSQL roles that were already created.

```sh
(
  set -eu
  umask 077
  creds=$(mktemp -d)
  trap 'rm -rf -- "$creds"' EXIT
  openssl rand -hex 32 > "$creds/admin"
  openssl rand -hex 32 > "$creds/replication"
  kt secret set postgres-ha pg-credentials \
    --from-file admin_password="$creds/admin" \
    --from-file replication_password="$creds/replication"
)
kt apply -f scripts/samples/postgres-active-passive.yaml --wait
kt get instances --box postgres-ha
```

## Verify the database

Use the instance IDs and node column from `kt get instances -b postgres-ha`.
Run the commands on each worker host. For the demo, replace
`/var/lib/kontiner/runc` with `"$WORKER_DIR/runc"`, for example
`/mnt/btrfs/kontiner-demo/runc`. The numeric user ID follows the PostgreSQL 17
Bookworm image. Kontiner's `Ready` status means the container process is
running; use this SQL to make sure the database and replication are ready. [Image definition](https://github.com/docker-library/postgres/blob/master/17/bookworm/Dockerfile)

```sh
sudo runc --root /var/lib/kontiner/runc exec --user 999:999 "$PRIMARY_ID" \
  psql -X -U postgres -d postgres -c 'SELECT usename, state, sync_state FROM pg_stat_replication;'
sudo runc --root /var/lib/kontiner/runc exec --user 999:999 "$STANDBY_ID" \
  psql -X -U postgres -d postgres -c 'SELECT pg_is_in_recovery(), pg_last_wal_replay_lsn();'
```

The primary should show `replicator`, `streaming`, and `async`. On the standby,
`pg_is_in_recovery()` should be `t` and the WAL replay position should be set. [Monitoring replication](https://www.postgresql.org/docs/17/warm-standby.html#STREAMING-REPLICATION)

## Manual failover

1. For a planned switchover, pause application writes. Note
   `SELECT pg_current_wal_flush_lsn();` on the primary and wait until
   `pg_last_wal_replay_lsn()` on the standby reaches that position. If the
   primary fails suddenly, transactions not yet copied can be lost, because
   replication is asynchronous. [Asynchronous replication](https://www.postgresql.org/docs/17/warm-standby.html#STREAMING-REPLICATION)
2. Copy the manifest and set `spec.replicas: 0` for `pg-primary`. Apply that
   copy. Make sure the old primary process has stopped before promoting. If the
   old worker cannot be reached, fence that host, for example by powering it
   off through infrastructure management. Keep `pg-primary` at zero replicas.
3. On the standby host, use the current instance ID to promote and verify.

   ```sh
   sudo runc --root /var/lib/kontiner/runc exec --user 999:999 "$STANDBY_ID" \
     psql -X -U postgres -d postgres -c 'SELECT pg_promote(true, 60);'
   sudo runc --root /var/lib/kontiner/runc exec --user 999:999 "$STANDBY_ID" \
     psql -X -U postgres -d postgres -c 'SELECT pg_is_in_recovery();'
   ```

   Move write connections to `pg-standby` once `pg_promote` returns `t` and
   `pg_is_in_recovery()` returns `f`. Use that hostname from inside the Box. To
   add redundancy again, create a new standby from the promoted primary. Keep
   the post-failover manifest as the configuration for the next deployment. [PostgreSQL promotion functions](https://www.postgresql.org/docs/17/functions-admin.html#FUNCTIONS-RECOVERY-CONTROL)
