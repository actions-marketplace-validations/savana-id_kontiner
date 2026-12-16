# Observability Box

This example sets up Prometheus and Grafana as one Box with two named Btrfs
volumes. Loki is provided by a separate Box. The manifest follows the
[Box design](../../docs/deploy-box.md). Deploying through `kt apply` waits on
the API and Box reconciliation.

## Build and configuration

From this directory, build both images. Replace `registry.lab.example` with a
private registry the workers can reach. For a release, use
`--build-arg BASE_IMAGE=repository@sha256:...` to pin the base image digest,
then record the digest of the built image for deployment.

```sh
docker build -f Containerfile.prometheus -t registry.lab.example/observability/prometheus:1 .
docker build -f Containerfile.grafana -t registry.lab.example/observability/grafana:1 .
docker push registry.lab.example/observability/prometheus:1
docker push registry.lab.example/observability/grafana:1
```

- Create `prometheus-data` and `grafana-data` as two independent volumes,
  writable by each image's UID/GID. Kontiner mounts them at `/prometheus` and
  `/var/lib/grafana`.
- Store Grafana's initial admin in Vault under the reference
  `kv/observability/grafana`. The renderer must produce the file
  `/run/secrets/grafana/admin_password`, readable by the Grafana UID. The
  initial password is only used when the Grafana database is created. For an
  existing volume, use Grafana's rotation mechanism.
- Provisioning gives Grafana the datasources `kontiner-prometheus` and
  `kontiner-loki`, with Prometheus as the default. The URLs use private Service
  DNS. If the lab's addresses differ, override `KONTINER_PROMETHEUS_URL` and
  `KONTINER_LOKI_URL` in Grafana's environment.
- The Prometheus configuration starts by scraping itself. Enable the
  `http_sd_configs` block in `prometheus.yml` once the master API serves
  discovery. Provide the CA file and client certificate as runtime secrets per
  the deployment's policy, and adjust the scrape scheme and credentials within
  the private network. Rebuild the image with the lab configuration. The
  Prometheus and Grafana endpoints in the example are only reached through
  private Services.

- The `grafana/grafana:*-slim` base does not ship the Prometheus and Loki
  datasource plugins and would download them from grafana.com into the data
  volume on every start. `Containerfile.grafana` installs both at build time
  into `/usr/share/grafana/plugins-kontiner` (in the image, not the volume) and
  turns off runtime installation (`GF_PLUGINS_PREINSTALL_DISABLED=true`), so
  Grafana can boot from an empty volume without internet access. The build
  still needs access to grafana.com; for a release, pin the versions with
  `--build-arg PROMETHEUS_PLUGIN_VERSION=... --build-arg LOKI_PLUGIN_VERSION=...`.
- The Grafana image also provisions Kontiner's built-in dashboards
  (`dashboards.yml` and `dashboards/`) into the Kontiner folder. The JSON files
  are generated from `internal/dashboards`; after changing a definition, run
  `go test ./internal/dashboards -update` before building. See
  [Grafana dashboards](../../docs/observability.md#grafana-dashboards).

Check the scrape syntax before pushing:

```sh
docker run --rm --entrypoint /bin/promtool \
  registry.lab.example/observability/prometheus:1 \
  check config /etc/prometheus/prometheus.yml
```

## Retention and recovery

Prometheus keeps its TSDB for 15 days or until the 5 GB size retention limit
is hit. Leave extra room for the WAL and compaction. Grafana and Loki retention
are separate. The Grafana volume stores SQLite and Grafana state, while metric
samples and logs follow each datasource's own retention.
[Prometheus storage retention](https://prometheus.io/docs/prometheus/latest/storage/) · [Grafana provisioning](https://grafana.com/docs/grafana/latest/administration/provisioning/)

To start from scratch, prepare two new volumes, the admin secret, and Service
DNS. Once both workloads are ready, check the query `up{job="prometheus"}`
through Grafana and look for one log line that was shipped to Loki. To test a
restart, recreate the instances with the old volumes and repeat the query for a
timestamp before the restart. Make sure the Grafana state is still there. To
recover from a backup, stop the writers before taking a consistent snapshot,
restore it to a new volume, verify the data, then mount the restored volume.
Starting with empty volumes initializes new storage and datasource
provisioning from the image.
