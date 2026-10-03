# Archived Code (consolidated 2026-09-25 audit)

These directories were consolidated out of the active tree. Content is
preserved for reference; nothing here is built, deployed, or maintained.

- `mobile-app-react-native/` — superseded React Native app; the Flutter app
  in `mobile/flutter_app` is canonical (see performance/mobile/flutter-tuning.md).
- `fraud-detection-superseded/` — duplicate of the canonical
  `payment-core/services/fraud-detection-service` (which owns the model
  runtime + bundle verifier).
- `recommended-features/` — feature forks whose canonical, Dockerised
  implementations live in `payment-core/services/{instant-settlement,qr-code-service}`.
- `../payment-core/services/_archived/settlement-engine/` — bookkeeping-only
  Go settlement engine that marked batches SETTLED without moving funds.
  The authoritative path is `payment-core/services/settlement` (Python,
  persistence-backed, saga-admitted) plus the TigerBeetle ledger.
- `../k8s/base-kubernetes-stub/` — merged from the duplicate `kubernetes/`
  root directory (contained only a stub base overlay).
