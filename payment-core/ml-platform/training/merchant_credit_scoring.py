"""Agentic merchant credit scoring — turns the fraud GNN into a cash-flow
underwriting model. Merchants get working-capital scored on their REAL
transaction graph (inflow regularity, counterparty diversity, growth,
chargeback ratio) — not collateral.

Reuses the leak-free discipline from feature_engineering.py: features are all
computable at decision time from posted transactions, never from outcomes.
Feeds the BNPL rail (bnpl/installments.go) and treasury underwriting via the
/merchant-credit/score endpoint shape.
"""
from __future__ import annotations

import json
import os
from dataclasses import dataclass, asdict

import numpy as np

FEATURES = [
    "monthly_inflow_kobo",        # avg monthly settlement inflow
    "inflow_cv",                  # coefficient of variation (regularity)
    "counterparty_diversity",     # unique payers / txn count
    "growth_3m",                  # 3-month inflow growth ratio
    "chargeback_ratio",           # chargebacks / txns
    "tenure_months",              # months on platform
    "avg_ticket_kobo",
    "weekend_ratio",              # weekend txns (lifestyle vs B2B signal)
    "refund_ratio",
    "graph_pagerank",             # merchant's position in the payment graph
    "graph_cluster_health",       # avg counterparty creditworthiness
]


@dataclass
class MerchantScore:
    merchant_id: str
    credit_limit_kobo: int
    pd: float                 # probability of default
    apr_bps: int
    grade: str                # A/B/C/D
    eligible_bnpl: bool
    requires_manual_review: bool = False


def _features(row: dict) -> np.ndarray:
    return np.array([row.get(f, 0.0) for f in FEATURES], dtype=np.float64)


class MerchantCreditModel:
    def __init__(self):
        self.model = None
        self.trained = False

    def train(self, rows: list[dict]) -> dict:
        from sklearn.ensemble import GradientBoostingClassifier
        from sklearn.model_selection import train_test_split
        from sklearn.metrics import roc_auc_score, brier_score_loss

        X = np.stack([_features(r) for r in rows])
        y = np.array([r["defaulted"] for r in rows])
        Xtr, Xte, ytr, yte = train_test_split(X, y, test_size=0.2, random_state=42)
        self.model = GradientBoostingClassifier(
            n_estimators=300, max_depth=4, learning_rate=0.05, subsample=0.8)
        self.model.fit(Xtr, ytr)
        p = self.model.predict_proba(Xte)[:, 1]
        self.trained = True
        return {"auc": float(roc_auc_score(yte, p)),
                "brier": float(brier_score_loss(yte, p))}

    def score(self, merchant_id: str, row: dict) -> MerchantScore:
        if not self.trained or self.model is None:
            return self._heuristic(merchant_id, row)
        pd = float(self.model.predict_proba(_features(row).reshape(1, -1))[0, 1])
        return self._to_score(merchant_id, row, pd)

    def _to_score(self, mid: str, row: dict, pd: float) -> MerchantScore:
        monthly = row.get("monthly_inflow_kobo", 0)
        # limit = monthly inflow × (1 − pd) × 1.5, capped
        limit = int(monthly * (1 - pd) * 1.5)
        limit = min(limit, 500_000_000)  # ₦5M cap
        grade = "A" if pd < 0.05 else "B" if pd < 0.15 else "C" if pd < 0.30 else "D"
        # APR clamped to [0, 2400] bps (0–24%): no negative or usurious rates.
        apr = max(0, min(2400, int(pd / 0.35 * 2400)))
        return MerchantScore(mid, limit, round(pd, 4), apr, grade, pd <= 0.35)

    def _heuristic(self, mid: str, row: dict) -> MerchantScore:
        # FAIL-CLOSED fallback: with no trained model we must NOT auto-issue
        # credit. Route to manual review with zero limit instead of guessing.
        return MerchantScore(mid, 0, 1.0, 0, "D", False, True)

    def save(self, path: str):
        import joblib
        joblib.dump(self.model, path)

    def load(self, path: str):
        import joblib
        self.model = joblib.load(path)
        self.trained = True


def generate_synthetic_merchants(n: int = 3000) -> list[dict]:
    rng = np.random.default_rng(11)
    rows = []
    for _ in range(n):
        tenure = rng.integers(1, 48)
        monthly = rng.lognormal(17, 1.2)          # kobo — wide merchant range
        cb = rng.beta(2, 200)                      # chargeback ratio
        reg = rng.uniform(0.05, 0.6)               # inflow CV
        # default risk: driven by chargebacks, irregularity, youth, low diversity
        pd = np.clip(0.45 * min(cb * 60, 1.0) + 0.35 * reg + 0.25 * (1 - min(tenure, 36) / 36)
                     + 0.10 * rng.random() - 0.15, 0.01, 0.7)
        defaulted = int(rng.random() < pd)
        rows.append({
            "monthly_inflow_kobo": monthly, "inflow_cv": reg,
            "counterparty_diversity": rng.uniform(0.1, 0.9),
            "growth_3m": rng.normal(1.05, 0.2), "chargeback_ratio": cb,
            "tenure_months": tenure, "avg_ticket_kobo": rng.lognormal(11, 1),
            "weekend_ratio": rng.uniform(0.05, 0.4), "refund_ratio": rng.beta(2, 100),
            "graph_pagerank": rng.uniform(0, 1), "graph_cluster_health": rng.uniform(0.3, 0.95),
            "defaulted": defaulted,
        })
    return rows


if __name__ == "__main__":
    # NOTE: all metrics below are SYNTHETIC-ONLY (generated data with a known
    # rule-based default process). They are a pipeline smoke check, NOT a
    # measure of production credit performance.
    rows = generate_synthetic_merchants()
    m = MerchantCreditModel()
    print("TRAIN_METRICS (synthetic-only)", json.dumps(m.train(rows)))
    os.makedirs("models", exist_ok=True)
    m.save("models/merchant_credit.joblib")
    s = m.score("m-test", rows[0])
    print("SAMPLE_SCORE", json.dumps(asdict(s)))
    # Untrained model must fail closed: no auto-issued limit.
    fresh = MerchantCreditModel()
    print("UNTRAINED_FALLBACK", json.dumps(asdict(fresh.score("m-new", rows[0]))))
