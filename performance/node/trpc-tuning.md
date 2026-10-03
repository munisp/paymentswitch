# Express/tRPC portal tuning (server/)

1. **HTTP agent keep-alive** for all outbound calls (Keycloak, S3, Slack):
   ```ts
   import http from "node:http";
   import https from "node:https";
   http.globalAgent = new http.Agent({ keepAlive: true, maxSockets: 256, keepAliveMsecs: 30000 });
   https.globalAgent = new https.Agent({ keepAlive: true, maxSockets: 256, keepAliveMsecs: 30000 });
   ```
2. **Compression**: `compression()` middleware with level 6, threshold 1KB,
   JSON + text only. Do not compress < 1KB (CPU cost > wire gain).
3. **Payload caps**: `express.json({ limit: "1mb" })` everywhere except the
   multipart OCR upload route (which streams via `storageMultipart.ts`).
4. **DB**: Drizzle pool via `pg.Pool({ max: 20, idleTimeoutMillis: 30000,
   connectionTimeoutMillis: 2000 })` behind PgBouncer; prepare statements
   (`drizzle-orm` prepared queries) for hot routers (transactions, sessions).
5. **tRPC batching**: the React client already batches; keep
   `batchLink`/`httpBatchStreamLink` and raise server body limits accordingly.
6. **Cache hot reads**: participant/merchant lookup, FX rates, fee tables →
   Redis with 30–300s TTL + versioned keys; invalidate on admin writes.
7. **Event loop health**: `eventLoopUtilization()` + `perf_hooks` timer lag
   metric to Prometheus; alert if p99 loop lag > 50ms.
8. **Cluster/pods**: run 1 Node process per pod, scale horizontally;
   `NODE_ENV=production`, `--max-old-space-size=1536`.
