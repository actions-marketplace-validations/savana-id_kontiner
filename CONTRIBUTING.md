# Contributing

Bug reports, documentation fixes, and code are all welcome. Issues and pull requests are in English.

## Before you start

- **Bug or idea:** open an issue. For a larger change, wait for an answer before writing code, so no work is lost.
- **Security problem:** do not open an issue. See [SECURITY.md](SECURITY.md).

## Set up

You need Linux, Go (the version in `go.mod`), and GNU Make.

```sh
make check          # format, vet, tests, build: the main part of CI
make test-install   # the installer
make test-action    # the GitHub Action, against a simulated lab
```

[DESIGN.md](DESIGN.md) (in Indonesian) explains the architecture, and the [operator guide](docs/README.md) how to run a cluster.

## Pull requests

- Keep one topic per pull request, split into commits by step.
- Add tests for changed behavior, and update the documentation with it.
- CI must pass before a merge. `main` accepts changes only through pull requests.
- Name a branch `docs/...` only if it changes nothing but documentation: no tests run for it.
- Merges to `main` that change more than documentation are released automatically. See the [workflows](.github/workflows/README.md).

## Sign your commits off

Sign off every commit with `git commit -s`. The `Signed-off-by` line says that you have the right to contribute the change, as described in the [Developer Certificate of Origin](https://developercertificate.org/).

Contributions are licensed under the [Apache License 2.0](LICENSE).
