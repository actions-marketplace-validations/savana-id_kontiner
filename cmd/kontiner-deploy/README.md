# cmd/kontiner-deploy

`main` for the `kontiner-deploy` GitHub Action binary. It reads GitHub's `INPUT_*` / `GITHUB_*` environment and calls [`internal/ghaction`](../../internal/ghaction), where all the logic lives.

```sh
go build -o bin/kontiner-deploy ./cmd/kontiner-deploy
```
