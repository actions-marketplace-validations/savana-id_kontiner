# internal/manifest

Parses and validates Box manifests (`kontiner.io/v1alpha1`): a Box document followed by its Workload, Service and Ingress documents. Decoding is strict — unknown fields are errors. Cluster-dependent checks (existing volumes, capacity) happen in the controller.

## Key files

- `manifest.go` — types, parsing, validation
- `samples_test.go` — validates every `scripts/samples/*.yaml`
- `testdata/` — fixtures extracted from the docs

## Test

```sh
go test ./internal/manifest
```
