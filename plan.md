# Plan — Fix all mapping/data-flow gaps

Stage 1 (parallel):
  A. Data-loss risks R1-R13: DB-backed Node outbox; awaited Kafka outbox +
     DLQ; awaited durable audit wired to money routers; transactional
     settlement; sanctions fail-closed; awaited idempotency; Postgres consent
     store; Permify in admission tx; Postgres-backed Go auth state; Kafka RF=3
     + DLQ compose; prod-gated dev-auth; Postgres FX locks; Redis rate limit.
  B. Orphan calls + dead handlers: implement/stub the 17 missing REST
     endpoints; mount KYB/killswitch/disputes/premiere-features handlers; wire
     push subscribe; route verify-2fa.
  C. Schema: writers for dead tables (or mark deprecated), resolve dual-writer
     drift, add encryption markers for PII columns.

Stage 2: integration build + tests green; regen patch; append report Part 13.
