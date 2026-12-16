# plugins

Example and first-party plugins. A plugin is a container image with a `descriptor.json` that registers new resource kinds with the master; see [`docs/plugin-kinds.md`](../docs/plugin-kinds.md).

- [`external-secret-operator-vault/`](external-secret-operator-vault) — sync Box Secrets from HashiCorp Vault.
- [`uptime/`](uptime) — an uptime-check kind (operator + per-node agent).

Each plugin folder has its own README with build and install steps.
