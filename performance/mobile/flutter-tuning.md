# Mobile performance tuning (mobile/ Flutter + mobile-app/ React Native)

> Note: the repo currently ships TWO mobile codebases (`mobile/` Flutter,
> `mobile-app/` React Native). Pick one (recommend Flutter for the fintech
> UI fidelity + AOT performance) and archive the other — see audit report
> §Orphan Code.

## Flutter (`mobile/flutter_app`)

1. **Build**: always `--release` (AOT). Enable `--split-debug-info` and
   `--obfuscate` for store builds. Target size < 25 MB via
   `--split-per-abi` / App Bundle.
2. **Startup**: defer non-critical init out of `main()`; show the shell
   immediately, hydrate state async. Target cold start < 1.5s on a
   Tecno Spark-class device (the realistic Nigerian mid-low tier).
3. **Images**: cache with `cached_network_image`, resize server-side,
   WebP/AVIF only.
4. **Jank**: anything above 16ms/frame is visible. Move JSON parsing,
   crypto (PIN hashing, device fingerprinting) and DB writes off the UI
   isolate via `compute()` / worker isolates.
5. **Networking**: single `http.Client` with connection reuse; request
   compression; certificate pinning (already required for payments);
   5s connect / 15s read timeouts with retry-with-jitter; offline queue
   replay (leverage `resilience/offline-queue` semantics).
6. **Low-bandwidth mode**: Nigeria-specific — 2G/3G fallback: payload
   minimisation (protobuf or trimmed DTOs), delta sync, image downgrade,
   and `bandwidth-adapter` integration.
7. **Battery/radio**: batch analytics + telemetry, FCM high-priority only
   for transaction alerts.

## React Native (`mobile-app/`) — if retained

1. Enable Hermes + Fabric (new architecture) — 30–50% startup win.
2. `react-native-mmkv` for session/settings storage (10× faster than AsyncStorage).
3. Inline requires + RAM bundles for Android cold start.
4. InteractionManager for post-navigation heavy work.

## Budgets (asserted in CI via Maestro/Detox + Firebase Test Lab)

| Metric | Budget |
|---|---|
| Cold start to interactive | < 1.5s mid-tier Android |
| Payment confirmation render | < 300ms after API 200 |
| Frame jank (P95) | < 16.7ms |
| APK/AAB download size | < 25MB |
| Crash-free sessions | > 99.8% |
