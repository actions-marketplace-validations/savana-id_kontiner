# systemd units

Unit files installed by `kt` on master and worker hosts (also shipped in each release).

- `kontiner-master.service` — the control plane (API, controller).
- `kontiner-worker.service` — a worker agent.
- `kontiner-master-worker.service` — the dedicated system worker that runs on the master host.
- `kontiner-control-plane.target` — groups the master-host units so they start and stop together.

Setup guides: [`docs/setup-master.md`](../../docs/setup-master.md), [`docs/setup-worker.md`](../../docs/setup-worker.md).
