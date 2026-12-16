# GitHub Actions example

- `deploy.yml` — workflow to copy into an application repo as `.github/workflows/deploy.yml`. Its header comments explain how to create a scoped deployer identity and which repository secrets to set.
- `box.yaml` — the Box manifest that workflow deploys (commit it as `deploy/box.yaml`).

The action itself is in [`actions/kontiner-deploy`](../../actions/kontiner-deploy).
