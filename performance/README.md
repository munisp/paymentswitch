# Performance Tuning Pack — Payment Switch

Goal: **industry-standard response times** for a payment switch:

| Path | p50 | p99 |
|---|---|---|
| Auth check (Keycloak token verify, local JWKS) | < 1 ms | < 5 ms |
| Fraud score (CPU ensemble, 21 features) | < 3 ms | < 10 ms |
| Ledger posting (TigerBeetle native, batched) | < 2 ms | < 10 ms |
| Payment authorization end-to-end | < 80 ms | < 250 ms |
| API gateway added latency (APISIX) | < 2 ms | < 8 ms |
| Mobile cold start (Flutter) | < 1.5 s | < 3 s |

## Contents

| File | Component | Key levers |
|---|---|---|
| `postgresql/postgresql.tuned.conf` | PostgreSQL | shared_buffers, WAL, JIT off, autovacuum |
| `redis/redis.tuned.conf` | Redis | io-threads, AOF everysec, LRU eviction |
| `kafka/server.tuned.properties` | Kafka | ISR=2, idempotent producers, lz4 |
| `apisix/apisix.tuned.yaml` | APISIX | keepalive pools, batch processors, limit-count |
| `nginx/nginx.tuned.conf` | NGINX edge | sendfile, keepalive, brotli, HTTP/2 |
| `go/runtime.md` | Go services | GOGC, GOMAXPROCS, pprof, pool sizing |
| `rust/release-profile.toml` | Rust services | lto, codegen-units=1, panic=abort, jemalloc |
| `node/trpc-tuning.md` | Express/tRPC | compression, keep-alive agents, payload caps |
| `mobile/flutter-tuning.md` | Mobile apps | AOT, isolate offloading, caching, startup |

## Golden rules

1. **Never trade durability for latency on the ledger path** — TigerBeetle
   and Postgres WAL settings keep full durability; latency comes from
   batching and locality, not from weakening fsync semantics.
2. **Pool everything** — DB connections (PgBouncer transaction mode),
   HTTP keep-alive upstreams, Kafka producers, TigerBeetle batches (≤ 8189
   transfers per request).
3. **Cache at the edge, not in the path** — JWKS keys, rate cards, FX
   rates, sanctions bloom filters; TTL + versioned invalidation.
4. **Measure with p99, not averages** — every tuned config ships a
   slowlog/`log_min_duration` threshold aligned to the budget table above.
5. **Budget regressions are CI failures** — see `loadtests/` and
   `load-testing/`; budgets are asserted in k6 thresholds.
