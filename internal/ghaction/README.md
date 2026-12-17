# internal/ghaction

Implements the `kontiner-deploy` GitHub Action: runs `kt apply --wait --output json` with credentials from secrets, then writes step outputs and a job summary. Credentials go to a private temp dir, never to the command line or outputs.

## Key files

- `ghaction.go` — inputs, run, outputs, summary

## Test

```sh
go test ./internal/ghaction
```
