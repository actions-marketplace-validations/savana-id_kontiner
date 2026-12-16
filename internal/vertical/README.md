# internal/vertical

Recommends CPU and memory (`verticalRecommend` mode) from high-percentile CPU, memory peak, throttling and OOM kills, and plans the resize once an operator approves it. Nothing is applied automatically.

## Key files

- `recommend.go` — recommendation
- `plan.go` — resize plan
- `board.go` — recommendation board

## Test

```sh
go test ./internal/vertical
```
