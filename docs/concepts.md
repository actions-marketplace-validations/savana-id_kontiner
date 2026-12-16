# Concepts

**Status**: Design. See [DESIGN.md](../DESIGN.md) for architecture details.

Kontiner manages Linux container workloads on a small cluster. Operators work through the `kt` CLI, which talks to the master API. The objects below are the units it manages.

## Object model

| Object | Purpose |
| --- | --- |
| **Box** | A named bundle that groups several objects (Volume, Workload, Service, Ingress) into one deploy unit. Applied, rolled back, and deleted together. |
| **Workload** | An application definition: image, replica count, rollout strategy, volume references, and scaling configuration. |
| **Revision** | A snapshot of the resolved deployment configuration (including the image digest and init profile). The basis for rollback. |
| **Instance** | One run of a workload on one worker, with a unique ID, generation, rootfs, namespaces, cgroup, and endpoint. |
| **Volume** | Persistent data (a Btrfs subvolume) with one owner and at most one writable attachment. |
| **Service** | A stable private name that points to the set of ready instance endpoints. |
| **Ingress** | A mapping from a public HTTP hostname/path to a Service, with TLS. |
| **Operation** | A record of an asynchronous operation (phase, targets, result, failure reason). Returned by mutations. |

## Box

The Box is the main deploy unit for operators. A Box binds its members into a versioned bundle.

- **Scope.** A Box is the unit of *apply and lifecycle*, not a boundary for *placement* or *isolation*. A Box does not force its members onto the same worker and is not a security boundary.
- **Membership.** Every member is owned by exactly one Box. Direct mutations of a Box-owned member are rejected; change it through a Box apply or rollback so revisions stay consistent.
- **Apply.** Creates a Box revision that records the members and each object's revision, then rolls out in order: Volume, Workload, Service, Ingress, waiting for member readiness.
- **Rollback.** Returns every member to a previous Box revision as a single operation.
- **Delete.** Removes the member Workloads, Services, and Ingresses. Volumes are detached from the Box without being deleted, because they have their own lifecycle.

See [Deploying a Box](deploy-box.md) for examples.

## Instance lifecycle

Apply stores the desired revision. Restart, stop/start, and move always create an instance with a new ID from the same revision; data on named volumes is kept. Startup, readiness, and liveness probes decide when an instance joins a Service and when it is replaced.
