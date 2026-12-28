# GitHub workflows

| Workflow | Runs on | What it does |
|---|---|---|
| `ci.yml` | every push and PR, except `docs/` branches | Format check, `go vet`, tests, build. |
| `action-e2e.yml` | push to `main`, release tags, and PRs, except from `docs/` branches | Runs the `kontiner-deploy` action on a real runner against a simulated lab cluster (`scripts/lab-sim.sh`). |
| `auto-release.yml` | after CI passes on `main` | Tags the newest commit with green CI as the next release (see `scripts/pick-release.sh`) and calls `release.yml`. Label a PR `release:minor` or `release:skip` to change the bump. Docs-only changes make no release. |
| `release.yml` | `vX.Y.Z` tag, or called by auto-release | Builds and publishes binaries, systemd units, `install.sh` and `SHA256SUMS` to GitHub Releases. |
| `codeql.yml` | push to `main`, every PR, and weekly | Scans the Go code and the workflows for security problems. |
| `scorecard.yml` | push to `main`, and weekly | Rates the repository's security practices with OpenSSF Scorecard. |
| `promote-action.yml` | manual (Actions tab) | Moves the action's `v1` tag to a checked release. |

Name a branch `docs/...` only when it changes nothing but documentation: its pull request runs no tests. They run on `main` after the merge, before a release.

To reproduce CI locally run `make check`.
