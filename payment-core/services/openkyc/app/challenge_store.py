"""Challenge store — Redis-backed with in-memory fallback.

Active liveness challenges must be shared across replicas (issue on pod A,
verify on pod B) and must be single-use + TTL-bound. Uses Redis SET NX with
PX TTL and GETDEL for atomic consume; falls back to the in-process dict when
Redis is absent (single-replica dev mode only — logged loudly).
"""
from __future__ import annotations

import json
import logging
import os
import threading
import time

log = logging.getLogger("openkyc.challenges")

REDIS_URL = os.environ.get("OPENKYC_REDIS_URL", "")
_KEY_PREFIX = "openkyc:challenge:"


class ChallengeStore:
    def put(self, challenge_id: str, data: dict, ttl_seconds: int) -> None: ...
    def consume(self, challenge_id: str) -> dict | None: ...  # atomic single-use


class RedisChallengeStore(ChallengeStore):
    def __init__(self, url: str):
        import redis

        self._r = redis.Redis.from_url(url, socket_timeout=2, socket_connect_timeout=2)

    def put(self, challenge_id: str, data: dict, ttl_seconds: int) -> None:
        self._r.set(_KEY_PREFIX + challenge_id, json.dumps(data),
                    px=ttl_seconds * 1000, nx=True)

    def consume(self, challenge_id: str) -> dict | None:
        raw = self._r.getdel(_KEY_PREFIX + challenge_id)
        return json.loads(raw) if raw else None


class MemoryChallengeStore(ChallengeStore):
    def __init__(self):
        self._store: dict[str, dict] = {}
        self._lock = threading.Lock()
        log.warning("OPENKYC_REDIS_URL unset — in-memory challenge store; "
                    "active liveness will break across replicas")

    def put(self, challenge_id: str, data: dict, ttl_seconds: int) -> None:
        with self._lock:
            self._store[challenge_id] = {**data, "_expires": time.time() + ttl_seconds}

    def consume(self, challenge_id: str) -> dict | None:
        with self._lock:
            c = self._store.pop(challenge_id, None)
        if not c or c["_expires"] < time.time():
            return None
        return c


_store: ChallengeStore | None = None


def get_store() -> ChallengeStore:
    global _store
    if _store is None:
        if REDIS_URL:
            try:
                _store = RedisChallengeStore(REDIS_URL)
            except Exception as e:
                log.error("redis challenge store init failed (%s); memory fallback", e)
                _store = MemoryChallengeStore()
        else:
            _store = MemoryChallengeStore()
    return _store
