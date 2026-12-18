# Shared data services

One `global` Box runs PostgreSQL and Redis; other Boxes use them over the instance network, on any worker. See [Sharing a Service with other Boxes](../../docs/networking.md#sharing-a-service-with-other-boxes).

- [`global.yaml`](global.yaml): the shared Box. `postgres` is shared with `shop` and `blog`, `redis` with every Box (`shareWith: ["*"]`).
- [`global-private-image.yaml`](global-private-image.yaml): the same Box with a third shared Service, `billing-api`, whose image is pulled from a private registry with `imagePullSecrets`. It shows how to add a Service to a shared Box: list every member and apply the whole file. See [Adding a Service to a shared Box](../../docs/networking.md#adding-a-service-to-a-shared-box).
- [`shop.yaml`](shop.yaml): a client. It connects to `postgres.global:5432` and `redis.global:6379`; its manifest needs no change for that.

```
 shop (worker a) ──┐                      ┌─ postgres.global:5432  (shop, blog)
 blog (worker b) ──┼── instance network ──┤
 any Box ──────────┘                      └─ redis.global:6379     (every Box)
```

Check from a client instance:

```sh
kt get svc -b global                                    # SHARED column
kt exec SHOP-INSTANCE -- getent hosts postgres.global   # resolves in shop
kt exec OTHER-INSTANCE -- getent hosts postgres.global  # nothing: not shared with it
```
