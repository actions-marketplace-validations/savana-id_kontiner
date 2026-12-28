# scripts

Helper scripts for development, testing and release. Most are wrapped by `make` targets.

| Script | Purpose |
|---|---|
| `setup-demo.sh` | One-machine demo: master + worker on this host, plus guided tours (`up`, `tour`, `monitoring`, `vault`, `postgres`). |
| `lab-sim.sh` | Simulated lab cluster (real master, simulated agents) for e2e tests without root or runc. |
| `dist.sh` | Builds release artifacts for a tag (`make dist TAG=vX.Y.Z`). |
| `pick-release.sh` | Picks the newest commit on `main` with green CI that is not released yet, and its tag (used by `auto-release.yml`). `test-pick-release.sh` tests it offline. |
| `next-tag.sh` | Computes the next release tag for a commit on `main` (used by `pick-release.sh`). |
| `test-install.sh` | Offline acceptance test for `install.sh` (`make test-install`). |
| `fake-releases.py` | Local HTTPS stand-in for GitHub Releases, used by `test-install.sh`. |
| `test-action.sh` | End-to-end test of the `kontiner-deploy` action (`make test-action`). |
| `run-composite.py` | Runs a composite GitHub Action locally, used by `test-action.sh`. |

Example Box manifests are in [`samples/`](samples).
