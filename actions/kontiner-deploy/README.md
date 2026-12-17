# kontiner-deploy action

Composite GitHub Action that applies a Kontiner Box manifest, waits for the rollout, and publishes the operation ID and Box status as step outputs and a job summary.

## Files

- `action.yml` — inputs, outputs and the composite steps.
- `setup.sh` — downloads `kt` and `kontiner-deploy` for a pinned release and verifies them against `SHA256SUMS` before running anything.

The Go logic lives in [`internal/ghaction`](../../internal/ghaction); the entry point is [`cmd/kontiner-deploy`](../../cmd/kontiner-deploy). A usage example is in [`examples/github-actions`](../../examples/github-actions).

## Test locally

```sh
make test-action   # runs scripts/test-action.sh
```
