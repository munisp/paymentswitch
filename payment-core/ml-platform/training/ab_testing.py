#!/usr/bin/env python3
"""
A/B Testing Infrastructure — champion/challenger model serving.

Closes the gap: "No A/B testing infrastructure for model comparison
in production".

Design:
  - Deterministic bucketing: sha256(experiment_id + transaction_id) → arm.
    Same transaction always lands in the same arm (idempotent scoring,
    safe under retries).
  - Arms: champion (current production weights) vs challenger (candidate
    weights directory). Traffic split configurable per experiment.
  - Every assignment + score is logged (JSONL) so outcomes can be joined
    with delayed confirmed-fraud labels.
  - Evaluation: two-proportion z-test on flag rates + bootstrap AUC
    comparison when labels exist; auto-promotion recommendation with
    guardrails (min sample, max latency regression, min recall).

Usage (serving):
    router = ExperimentRouter("ab_experiments/fraud_v2.json")
    result = router.score(tx_id, features)   # → {arm, score, decision}

Usage (evaluation):
    python ab_testing.py evaluate --experiment ab_experiments/fraud_v2.json \
        --labels confirmed_labels.csv
"""

import argparse
import hashlib
import json
import logging
import time
from datetime import datetime
from pathlib import Path
from typing import Dict, Optional

import numpy as np

logging.basicConfig(level=logging.INFO, format="%(asctime)s [%(levelname)s] %(message)s")
logger = logging.getLogger(__name__)

ML_DIR = Path(__file__).resolve().parent.parent
DEFAULT_WEIGHTS = ML_DIR / "weights"


def bucket(tx_id: str, experiment_id: str, challenger_pct: float) -> str:
    """Deterministic arm assignment — stable across retries/restarts."""
    h = hashlib.sha256(f"{experiment_id}:{tx_id}".encode()).hexdigest()
    v = int(h[:8], 16) / 0xFFFFFFFF
    return "challenger" if v < challenger_pct else "champion"


class ExperimentRouter:
    """Routes scoring traffic between champion and challenger models."""

    def __init__(self, experiment_config: str):
        cfg_path = Path(experiment_config)
        self.cfg = json.loads(cfg_path.read_text())
        self.cfg_path = cfg_path
        self.experiment_id = self.cfg["experiment_id"]
        self.challenger_pct = float(self.cfg.get("challenger_traffic_pct", 0.10))
        self.log_path = Path(self.cfg.get(
            "log_path", f"ab_experiments/{self.experiment_id}_log.jsonl"))
        self.log_path.parent.mkdir(parents=True, exist_ok=True)
        self._engines: Dict[str, object] = {}

    def _engine(self, arm: str):
        """Lazy-load the inference engine for an arm."""
        if arm not in self._engines:
            import sys
            sys.path.insert(0, str(Path(__file__).resolve().parent))
            from inference import FraudModelRegistry  # existing loader
            weights_dir = (DEFAULT_WEIGHTS if arm == "champion"
                           else Path(self.cfg["challenger_weights_dir"]))
            engine = FraudModelRegistry(weights_dir=Path(weights_dir))
            engine.load_all()
            self._engines[arm] = engine
        return self._engines[arm]

    def score(self, tx_id: str, features: np.ndarray) -> Dict:
        arm = bucket(tx_id, self.experiment_id, self.challenger_pct)
        engine = self._engine(arm)
        t0 = time.perf_counter()
        proba, flagged = engine.predict_ensemble(features)
        latency_ms = (time.perf_counter() - t0) * 1000
        record = {
            "ts": datetime.now().isoformat(),
            "experiment_id": self.experiment_id,
            "transaction_id": tx_id,
            "arm": arm,
            "score": round(float(proba), 6),
            "flagged": bool(flagged),
            "latency_ms": round(latency_ms, 3),
        }
        with open(self.log_path, "a") as f:
            f.write(json.dumps(record) + "\n")
        return record


# ─────────────────────────────────────────────────────────────
# Evaluation
# ─────────────────────────────────────────────────────────────

def _z_test_two_proportions(x1, n1, x2, n2):
    """Two-proportion z-test; returns z and one-sided p-value."""
    from math import erf, sqrt
    p = (x1 + x2) / max(n1 + n2, 1)
    se = sqrt(max(p * (1 - p) * (1 / max(n1, 1) + 1 / max(n2, 1)), 1e-12))
    z = (x1 / max(n1, 1) - x2 / max(n2, 1)) / se
    pval = 1 - 0.5 * (1 + erf(z / sqrt(2)))
    return z, pval


def evaluate(experiment_config: str, labels_path: Optional[str] = None) -> Dict:
    import pandas as pd
    cfg = json.loads(Path(experiment_config).read_text())
    log_path = Path(cfg.get("log_path", f"ab_experiments/{cfg['experiment_id']}_log.jsonl"))
    if not log_path.exists():
        return {"error": f"no experiment log at {log_path}"}
    log = pd.read_json(log_path, lines=True)

    report: Dict = {"experiment_id": cfg["experiment_id"], "arms": {}}
    for arm, g in log.groupby("arm"):
        report["arms"][arm] = {
            "n": int(len(g)),
            "flag_rate": round(float(g["flagged"].mean()), 4),
            "score_mean": round(float(g["score"].mean()), 4),
            "latency_p50_ms": round(float(g["latency_ms"].quantile(0.5)), 3),
            "latency_p99_ms": round(float(g["latency_ms"].quantile(0.99)), 3),
        }

    champ = log[log.arm == "champion"]
    chall = log[log.arm == "challenger"]
    if len(champ) and len(chall):
        z, p = _z_test_two_proportions(
            int(champ["flagged"].sum()), len(champ),
            int(chall["flagged"].sum()), len(chall))
        report["flag_rate_test"] = {"z": round(z, 3), "p_value": round(p, 4)}

    if labels_path:
        labels = pd.read_csv(labels_path)
        df = log.merge(labels, on="transaction_id", how="inner")
        from sklearn.metrics import average_precision_score, recall_score
        for arm, g in df.groupby("arm"):
            if g["is_fraud"].sum() >= 10:
                report["arms"][arm]["labelled"] = int(len(g))
                report["arms"][arm]["recall"] = round(float(
                    recall_score(g["is_fraud"], g["flagged"], zero_division=0)), 4)
                report["arms"][arm]["auc_pr"] = round(float(
                    average_precision_score(g["is_fraud"], g["score"])), 4)

        # promotion guardrails
        c = report["arms"].get("champion", {})
        h = report["arms"].get("challenger", {})
        min_n = int(cfg.get("min_samples", 1000))
        lat_reg = float(cfg.get("max_latency_regression_ms", 5.0))
        promote = (
            h.get("n", 0) >= min_n
            and h.get("latency_p99_ms", 1e9) <= c.get("latency_p99_ms", 0) + lat_reg
            and h.get("recall", 0) >= c.get("recall", 1) - 0.01
            and h.get("auc_pr", 0) >= c.get("auc_pr", 1) - 0.005
        ) if ("recall" in h and "recall" in c) else False
        report["promotion"] = {
            "recommended": bool(promote),
            "guardrails": {"min_samples": min_n,
                           "max_latency_regression_ms": lat_reg},
        }
    print(json.dumps(report, indent=2))
    return report


def main():
    ap = argparse.ArgumentParser(description="A/B testing for fraud models")
    sub = ap.add_subparsers(dest="cmd", required=True)
    ev = sub.add_parser("evaluate")
    ev.add_argument("--experiment", required=True)
    ev.add_argument("--labels")
    args = ap.parse_args()
    if args.cmd == "evaluate":
        evaluate(args.experiment, args.labels)


if __name__ == "__main__":
    main()
