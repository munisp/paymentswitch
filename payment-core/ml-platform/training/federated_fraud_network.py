"""Federated fraud-intelligence network — member institutions share fraud
SIGNALS (mule-graph embeddings, device fingerprints, mule-account hashes) as
privacy-preserving vectors, never raw PII. The shared model learns network-wide
mule rings that no single institution can see alone.

Privacy design:
  - Only embeddings (float vectors) and HMAC'd identifiers are exchanged —
    never names, account numbers, or transaction narrations.
  - Differential-privacy noise (Gaussian, calibrated to a stated ε per round)
    is added client-side, with a privacy accountant composing ε across rounds.
  - SECURE AGGREGATION IS NOT IMPLEMENTED. Updates are protected ONLY by
    client-side DP noise; the server can observe each institution's
    individual noisy update. Do not describe this as masked/secure-aggregated.

This is FedAvg over per-institution GNN encoders with DP-only protection.
"""
from __future__ import annotations

import hashlib
import hmac as _hmac
import json
import os
from dataclasses import dataclass

import numpy as np


def hash_identifier(identifier: str, network_key: bytes) -> str:
    """HMAC an identifier (account/device) with the shared network key so the
    same entity matches across institutions without revealing the raw value."""
    return _hmac.new(network_key, identifier.encode(), hashlib.sha256).hexdigest()


@dataclass
class InstitutionUpdate:
    institution_hash: str
    embedding_grad: np.ndarray   # DP-noised gradient (NOT masked — no secure aggregation)
    n_samples: int


def gaussian_sigma(epsilon: float, delta: float = 1e-5, clip: float = 0.1) -> float:
    """Noise scale for the Gaussian mechanism at (ε,δ)-DP with L2 clip `clip`."""
    return clip * np.sqrt(2 * np.log(1.25 / delta)) / epsilon


def add_dp_noise(vec: np.ndarray, epsilon: float = 1.0, delta: float = 1e-5,
                 clip: float = 0.1, sigma: float | None = None) -> np.ndarray:
    """Gaussian mechanism for (ε,δ)-DP. Clip to `clip` then add calibrated
    noise. Defaults are a sane operating point: clip=0.1 with ε≈1 per round
    at δ=1e-5 (σ ≈ 0.48)."""
    if sigma is None:
        sigma = gaussian_sigma(epsilon, delta, clip)
    norm = np.linalg.norm(vec)
    clipped = vec / max(1.0, norm / clip)
    return clipped + np.random.normal(0, sigma, vec.shape)


class PrivacyAccountant:
    """Tracks DP spend across federated rounds.

    Records per-round (ε,δ) and reports the composed budget. Plain
    composition (ε_total = Σ εᵢ) is reported as a conservative upper bound;
    an RDP approximation for the Gaussian mechanism (RDP order α:
    ε(α) = α·εᵢ²·... via noise multiplier z: α/(2z²), converted back at the
    target δ) is reported as the tighter estimate.
    """

    def __init__(self, delta: float = 1e-5, clip: float = 0.1):
        self.delta = delta
        self.clip = clip
        self.rounds: list[float] = []  # per-round ε

    def spend(self, epsilon: float):
        self.rounds.append(epsilon)

    def composed_epsilon_plain(self) -> float:
        """Conservative upper bound (plain composition)."""
        return sum(self.rounds)

    def composed_epsilon_rdp(self) -> float:
        """Tighter RDP-based composition for the Gaussian mechanism."""
        if not self.rounds:
            return 0.0
        # noise multiplier z = σ/clip for each round's εᵢ
        alphas = np.arange(2, 64)
        best = np.inf
        for a in alphas:
            # noise multiplier z = σ/clip for each round's per-round εᵢ
            rdp = 0.0
            for e in self.rounds:
                z = np.sqrt(2 * np.log(1.25 / self.delta)) / e
                rdp += a / (2.0 * z * z)
            eps = rdp + np.log(1 / self.delta) / (a - 1)
            best = min(best, eps)
        return float(best)

    def report(self) -> dict:
        return {
            "rounds": len(self.rounds),
            "epsilon_per_round": self.rounds[-1] if self.rounds else 0.0,
            "epsilon_composed_rdp": round(self.composed_epsilon_rdp(), 3),
            "epsilon_plain_upper_bound": round(self.composed_epsilon_plain(), 3),
            "delta": self.delta,
            "warning": "plain composition is a LOOSE upper bound; use the RDP "
                       "estimate for budgeting and re-tune clip/σ if composed "
                       "ε exceeds policy.",
        }


class FederatedServer:
    """Aggregates institution DP-noised updates (sample-weighted mean) and
    applies them with a server learning rate. NOTE: no secure aggregation —
    the server sees each individual (DP-noised) update."""

    def __init__(self, dim: int, lr: float = 0.1):
        self.dim = dim
        self.lr = lr  # server learning rate: global += lr * aggregate
        self.global_embedding = np.zeros(dim)
        self.rounds = 0
        self.accountant = PrivacyAccountant()
        self.mule_registry: dict[str, float] = {}  # hashed id → risk score

    def aggregate(self, updates: list[InstitutionUpdate], epsilon_per_round: float = 1.0) -> np.ndarray:
        if not updates:
            return self.global_embedding
        total_w = sum(u.n_samples for u in updates)
        agg = sum(u.embedding_grad * u.n_samples for u in updates) / total_w
        self.global_embedding += self.lr * agg
        self.rounds += 1
        self.accountant.spend(epsilon_per_round)
        return self.global_embedding

    def register_mule_signal(self, hashed_id: str, risk: float):
        """Institutions push mule-account risk signals (hashed, not raw)."""
        # network max: the strongest signal wins (a mule flagged anywhere)
        self.mule_registry[hashed_id] = max(risk, self.mule_registry.get(hashed_id, 0.0))

    def check(self, identifier: str, network_key: bytes) -> float:
        """Any member checks a counterparty against the network registry."""
        h = hash_identifier(identifier, network_key)
        return self.mule_registry.get(h, 0.0)


class InstitutionClient:
    """Runs at each member institution: local GNN encoder + client-side DP
    noise (no masking — secure aggregation is NOT implemented)."""

    def __init__(self, institution_id: str, network_key: bytes, dim: int,
                 epsilon: float = 1.0, clip: float = 0.1):
        self.id_hash = hash_identifier(institution_id, network_key)
        self.key = network_key
        self.dim = dim
        self.epsilon = epsilon
        self.clip = clip

    def local_update(self, local_grad: np.ndarray, n_samples: int) -> InstitutionUpdate:
        assert local_grad.shape == (self.dim,)
        noisy = add_dp_noise(local_grad, self.epsilon, clip=self.clip)
        return InstitutionUpdate(self.id_hash, noisy, n_samples)

    def flag_mule(self, account_number: str, risk: float) -> tuple[str, float]:
        """Hash the account before it ever leaves the institution."""
        return hash_identifier(account_number, self.key), risk


def network_key_from_env() -> bytes:
    """The HMAC network key MUST come from the FRAUDNET_HMAC_KEY env var.
    A hard-coded key would let anyone with source access forge cross-
    institution identifier matches, so we refuse to start without it."""
    key = os.environ.get("FRAUDNET_HMAC_KEY")
    if not key:
        raise RuntimeError(
            "FRAUDNET_HMAC_KEY is not set: refusing to start the fraud network. "
            "Set it to the shared HMAC key provisioned for member institutions.")
    return key.encode()


def simulate_federation(n_institutions: int = 5, dim: int = 16, rounds: int = 10):
    """Demonstrates federated rounds of DP-noised updates (secure aggregation
    NOT implemented — server sees individual noisy updates); mule signals
    propagate network-wide without raw PII."""
    rng = np.random.default_rng(3)
    key = network_key_from_env()
    server = FederatedServer(dim)
    clients = [InstitutionClient(f"bank-{i}", key, dim) for i in range(n_institutions)]

    for r in range(rounds):
        updates = [c.local_update(rng.normal(0, 0.1, dim), n_samples=rng.integers(100, 1000))
                   for c in clients]
        server.aggregate(updates, epsilon_per_round=clients[0].epsilon)

    # bank-0 detects a mule, flags it; bank-3 checks the same account
    mule_acct = "0123456789"
    h, risk = clients[0].flag_mule(mule_acct, 0.92)
    server.register_mule_signal(h, risk)
    # the raw account number never crossed the wire — only the hash
    cross = server.check(mule_acct, clients[3].key)
    return {
        "rounds": server.rounds,
        "global_norm": float(np.linalg.norm(server.global_embedding)),
        "cross_institution_mule_risk": cross,
        "registry_size": len(server.mule_registry),
        "privacy": server.accountant.report(),
    }


if __name__ == "__main__":
    print("FEDERATION_SIM", json.dumps(simulate_federation()))
