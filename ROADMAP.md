# Roadmap

What comes next, in order of priority. It is a direction, not a promise, and has no dates. Detailed work items are in [tasks.md](tasks.md) (in Indonesian).

## Now: reliability

- Restore drills: a volume and a master, from [backups](docs/backup.md)
- Failure tests on a real cluster: load balancing, a lost worker, disk pressure, a lost control plane ([test plan](docs/testing.md))
- A long run of real workloads without data loss

## Next

- Replace workloads without volumes when a node dies. Workloads with volumes are never moved without proof that the old writer stopped
- Finish CPU autoscaling for stateless workloads

## Later

- Tenants that own several Boxes, with their own access scope and quotas
- Resize recommendations for workloads

## Not planned

- Compatibility with the Kubernetes API
- Isolation strong enough for tenants who run code that does not trust each other. That needs separate hosts or VMs

To suggest a change, open an issue.
