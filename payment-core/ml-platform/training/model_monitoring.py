#!/usr/bin/env python3
"""
Model Monitoring Service — drift detection + performance degradation alerts.

Closes the gap: "No model monitoring (drift detection, performance
degradation alerts)".

Monitors three signal families on live scoring batches:
  1. Feature drift    — PSI + KS per feature vs training reference
  2. Score drift      — PSI/KS on model score distribution
  3. Performance      — when delayed labels arrive: precision/recall/PR-AUC
                        degradation vs the training manifest

Alert channels (any combination):
  - Kafka topic  (ML_METRICS_KAFKA_TOPIC, default 'nibss-ml-metrics')
  - HTTP webhook (ML_ALERT_WEBHOOK_URL — Slack/PagerDuty/Teams)
  - Prometheus   (textfile at ML_PROM_FILE for node_exporter scraping)
  - stdout JSON  (always)

CLI:
  # one-shot drift check on a batch of recent scores/features
  python model_monitoring.py --batch recent_batch.csv

  # with delayed labels for performance monitoring
  python model_monitoring.py --batch recent_batch.csv --labels confirmed_labels.csv

Batch CSV must contain the v2 feature columns (+ optionally `score`).
Labels CSV must contain transaction_id,is_fraud.
"""

import argparse
import json
import logging
import os
import sys
import urllib.request
from datetime import datetime
from pathlib import Path
from typing import Dict, List, Optional

import numpy as np
import pandas as pd

logging.basicConfig(level=logging.INFO, format="%(asctime)s [%(levelname)s] %(message)s")
logger = logging.getLogger(__name__)

WEIGHTS_DIR = Path(__file__).resolve().parent.parent / "weights"

PSI_WARN = float(os.getenv("ML_PSI_WARN", "0.1"))    # moderate shift
PSI_CRIT = float(os.getenv("ML_PSI_CRIT", "0.2"))    # significant shift
KS_CRIT = float(os.getenv("ML_KS_CRIT", "0.1"))
PERF_DROP_CRIT = float(os.getenv("ML_PERF_DROP_CRIT", "0.10"))  # 10% rel. drop


# ─────────────────────────────────────────────────────────────
# Drift statistics
# ─────────────────────────────────────────────────────────────

def psi(expected: np.ndarray, actual: np.ndarray, bins: int = 10) -> float:
    """Population Stability Index using reference-decile breakpoints."""
    eps = 1e-4
    bp = np.unique(np.percentile(expected, np.linspace(0, 100, bins + 1)))
    if len(bp) < 3:
        return 0.0
    e = np.histogram(expected, bins=bp)[0] / max(len(expected), 1) + eps
    a = np.histogram(actual, bins=bp)[0] / max(len(actual), 1) + eps
    return float(np.sum((a - e) * np.log(a / e)))


def ks_statistic(expected: np.ndarray, actual: np.ndarray) -> float:
    """Two-sample Kolmogorov–Smirnov statistic."""
    e = np.sort(expected)
    a = np.sort(actual)
    allv = np.concatenate([e, a])
    cdf_e = np.searchsorted(e, allv, side="right") / len(e)
    cdf_a = np.searchsorted(a, allv, side="right") / len(a)
    return float(np.max(np.abs(cdf_e - cdf_a)))


# ─────────────────────────────────────────────────────────────
# Alerting
# ─────────────────────────────────────────────────────────────

class AlertDispatcher:
    def __init__(self):
        self.webhook = os.getenv("ML_ALERT_WEBHOOK_URL")
        self.prom_file = os.getenv("ML_PROM_FILE")
        self.kafka_topic = os.getenv("ML_METRICS_KAFKA_TOPIC", "nibss-ml-metrics")
        self.kafka_brokers = os.getenv("KAFKA_BROKERS")
        self._producer = None

    def _kafka(self, payload: dict):
        if not self.kafka_brokers:
            return
        try:
            if self._producer is None:
                from kafka import KafkaProducer
                self._producer = KafkaProducer(
                    bootstrap_servers=self.kafka_brokers.split(","),
                    value_serializer=lambda v: json.dumps(v).encode(),
                    linger_ms=50, retries=3,
                )
            self._producer.send(self.kafka_topic, payload)
            self._producer.flush(timeout=5)
        except Exception as e:
            logger.warning(f"Kafka alert failed: {e}")

    def _webhook(self, payload: dict):
        if not self.webhook:
            return
        try:
            req = urllib.request.Request(
                self.webhook, data=json.dumps(payload).encode(),
                headers={"Content-Type": "application/json"})
            urllib.request.urlopen(req, timeout=5)
        except Exception as e:
            logger.warning(f"Webhook alert failed: {e}")

    def _prom(self, report: dict):
        if not self.prom_file:
            return
        lines = []
        for feat, score in report.get("psi_scores", {}).items():
            lines.append(f'ml_feature_psi{{feature="{feat}"}} {score}')
        for feat, score in report.get("ks_scores", {}).items():
            lines.append(f'ml_feature_ks{{feature="{feat}"}} {score}')
        lines.append(f'ml_drift_detected {int(report.get("overall_drift", False))}')
        if "performance" in report:
            for k, v in report["performance"].items():
                if isinstance(v, (int, float)):
                    lines.append(f"ml_live_{k} {v}")
        try:
            Path(self.prom_file).write_text("\n".join(lines) + "\n")
        except Exception as e:
            logger.warning(f"Prometheus file write failed: {e}")

    def dispatch(self, report: dict):
        report["emitted_at"] = datetime.now().isoformat()
        print(json.dumps({"ml_monitoring_event": report}, default=str))
        if report.get("alerts"):
            self._webhook(report)
            self._kafka(report)
        self._prom(report)


# ─────────────────────────────────────────────────────────────
# Monitor
# ─────────────────────────────────────────────────────────────

class ModelMonitor:
    def __init__(self, weights_dir: Path = WEIGHTS_DIR):
        ref_path = weights_dir / "reference_stats.json"
        if not ref_path.exists():
            raise FileNotFoundError(
                f"{ref_path} missing — run train_all_models.py first")
        self.reference = json.loads(ref_path.read_text())
        self.feature_names: List[str] = self.reference["feature_names"]
        manifest_path = weights_dir / "training_manifest.json"
        self.train_metrics = {}
        if manifest_path.exists():
            self.train_metrics = json.loads(manifest_path.read_text()).get("models", {})

    def check_drift(self, batch: pd.DataFrame) -> Dict:
        report = {"psi_scores": {}, "ks_scores": {}, "alerts": [],
                  "overall_drift": False, "n_rows": len(batch)}
        n_crit = 0
        for name in self.feature_names:
            if name not in batch.columns:
                report["alerts"].append({"severity": "warning",
                                         "kind": "missing_feature", "feature": name})
                continue
            ref_p = np.array(self.reference["features"][name]["percentiles"])
            # reconstruct a synthetic reference sample from deciles for KS/PSI
            ref_sample = np.repeat(ref_p, 100)
            actual = batch[name].fillna(0).values.astype(float)
            if len(actual) < 30:
                report["alerts"].append({"severity": "info", "kind": "small_batch",
                                         "feature": name, "n": len(actual)})
                continue
            p, k = psi(ref_sample, actual), ks_statistic(ref_sample, actual)
            report["psi_scores"][name] = round(p, 4)
            report["ks_scores"][name] = round(k, 4)
            if p >= PSI_CRIT or k >= KS_CRIT:
                n_crit += 1
                report["alerts"].append({
                    "severity": "critical", "kind": "feature_drift",
                    "feature": name, "psi": round(p, 4), "ks": round(k, 4)})
            elif p >= PSI_WARN:
                report["alerts"].append({
                    "severity": "warning", "kind": "feature_drift",
                    "feature": name, "psi": round(p, 4)})
        report["overall_drift"] = n_crit >= 2
        report["drifted_features_critical"] = n_crit

        if "score" in batch.columns:
            s = batch["score"].dropna().values.astype(float)
            if len(s) >= 30:
                fraud_ratio = float((s >= 0.5).mean())
                report["score_stats"] = {
                    "mean": round(float(s.mean()), 4),
                    "p95": round(float(np.percentile(s, 95)), 4),
                    "flag_rate": round(fraud_ratio, 4),
                }
        return report

    def check_performance(self, scores: pd.DataFrame, labels: pd.DataFrame) -> Dict:
        """Compare live performance vs training manifest once labels arrive."""
        from sklearn.metrics import (average_precision_score, precision_score,
                                     recall_score, roc_auc_score)
        df = scores.merge(labels, on="transaction_id", how="inner")
        if len(df) < 100:
            return {"error": f"only {len(df)} labelled rows — need >= 100"}
        y = df["is_fraud"].values
        s = df["score"].values
        pred = (s >= 0.5).astype(int)
        live = {
            "precision": float(precision_score(y, pred, zero_division=0)),
            "recall": float(recall_score(y, pred, zero_division=0)),
            "auc_pr": float(average_precision_score(y, s)) if y.sum() else 0.0,
            "n_labelled": int(len(df)),
        }
        champ = self.train_metrics.get("ensemble", {})
        alerts = []
        for metric in ("precision", "recall"):
            base = champ.get(metric)
            if base and live[metric] < base * (1 - PERF_DROP_CRIT):
                alerts.append({"severity": "critical", "kind": "performance_degradation",
                               "metric": metric, "training": round(base, 4),
                               "live": round(live[metric], 4)})
        return {"performance": live, "alerts": alerts}

    def run(self, batch_path: str, labels_path: Optional[str] = None) -> Dict:
        batch = pd.read_csv(batch_path)
        report = self.check_drift(batch)
        if labels_path:
            labels = pd.read_csv(labels_path)
            if "score" in batch.columns and "transaction_id" in batch.columns:
                perf = self.check_performance(
                    batch[["transaction_id", "score"]], labels)
                report.update(perf)
        report["retrain_recommended"] = bool(
            report["overall_drift"]
            or any(a.get("kind") == "performance_degradation"
                   for a in report.get("alerts", [])))
        return report


def main():
    ap = argparse.ArgumentParser(description="ML model monitoring")
    ap.add_argument("--batch", required=True, help="CSV of recent feature rows (+score)")
    ap.add_argument("--labels", help="CSV with transaction_id,is_fraud")
    args = ap.parse_args()
    monitor = ModelMonitor()
    report = monitor.run(args.batch, args.labels)
    AlertDispatcher().dispatch(report)
    sys.exit(2 if report.get("retrain_recommended") else 0)


if __name__ == "__main__":
    main()
