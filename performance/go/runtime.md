# Go services runtime tuning

## Environment (set in every deployment manifest)

```yaml
env:
  - name: GOGC
    value: "50"            # default 100 doubles heap before GC; 50 halves pause-inducing growth
  - name: GOMEMLIMIT
    value: "1700MiB"       # ~85% of container limit — soft memory cap, prevents OOM kills
  - name: GOMAXPROCS
    value: "4"             # match CPU limit (or use automaxprocs)
```

## Service-level checklist

1. **HTTP servers**: always set `ReadTimeout`/`WriteTimeout`/`IdleTimeout`
   (5s/30s/90s) and `MaxHeaderBytes`. Never `http.ListenAndServe` bare.
2. **DB pools**: `SetMaxOpenConns(2×vCPU)`, `SetMaxIdleConns(=MaxOpen)`,
   `SetConnMaxLifetime(5m)` — unbounded pools collapse under PgBouncer.
3. **TigerBeetle client** (`middleware/tigerbeetle/client.go`): currently a
   10s-timeout HTTP-gateway wrapper issuing single transfers. Move hot paths
   to the **native protocol client** and **batch up to 8189 transfers per
   request** — this alone is worth 10–50× on settlement throughput.
4. **Kafka producers**: `linger.ms=5`, `batch.size=64KB`, lz4, idempotent.
5. **pprof**: expose `/debug/pprof` on an internal listener; scrape in
   staging; alert on goroutine count growth (leak signal).
6. **JSON**: prefer `jsoniter`/`go-json` on hot encode paths; avoid
   `interface{}` payloads in the ledger path.
7. **Build**: `-ldflags="-s -w"`, CGO disabled unless a driver needs it;
   pin `GOFLAGS=-mod=readonly` in CI.

## Rust services

See `rust/release-profile.toml`. Copy its `[profile.release]` block into
each service's Cargo.toml (`lto = "fat"`, `codegen-units = 1`,
`panic = "abort"`, `strip = true`) and use `jemallocator` as the global
allocator for the gateway-engine and sanctions-engine (allocation-heavy).
