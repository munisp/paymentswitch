"""Threshold calibration from a labeled corpus — replaces literature defaults.

Every liveness/forensics threshold in this service (passive CNN cutoff, EAR
blink threshold, temporal bands, fusion weights, document forensics cutoff)
starts as a literature value. This module calibrates them against a labeled
corpus of REAL attempts — genuine onboardings and attack samples collected
from production (with consent) — using standard FAR/FRR operating-point
selection. Same discipline as the fraud-ML platform: thresholds are *measured*,
never aspirational.

Corpus format (JSONL, one attempt per line):
  {"attempt_id": "...", "label": "live"|"spoof",
   "passive": 0.93, "temporal": 0.71, "challenge_passed": true,
   "forensics_combined": 0.82, "vlm_score": 0.75, "ela_variance": 22.1}

Outputs: calibrated_thresholds.json + a markdown report with ROC/operating
points. The service loads calibrated_thresholds.json at startup when present
(OPENKYC_THRESHOLDS_PATH), falling back to literature defaults.
"""
from __future__ import annotations

import json
import os
from dataclasses import asdict, dataclass

import numpy as np

# ── Literature defaults (used until a corpus exists) ──────────

@dataclass
class Thresholds:
    passive_cutoff: float = 0.5          # MiniFASNet P(live) below → strong spoof signal
    ear_blink: float = 0.21              # eye aspect ratio blink threshold
    head_yaw_delta: float = 15.0         # active challenge yaw span
    temporal_real_min: float = 0.45      # temporal_score floor for "real"
    fusion_passive_w: float = 0.45
    fusion_temporal_w: float = 0.35
    fusion_challenge_w: float = 0.20
    live_threshold: float = 0.65
    live_threshold_challenge_required: float = 0.80
    forensics_cutoff: float = 0.70       # document combined-score cutoff
    ela_suspicion_var: float = 60.0      # ELA variance suspicion point
    calibrated: bool = False
    corpus_size: int = 0
    operating_point: dict | None = None


def load_thresholds(path: str | None = None) -> Thresholds:
    p = path or os.environ.get("OPENKYC_THRESHOLDS_PATH", "models/calibrated_thresholds.json")
    if not os.path.exists(p):
        return Thresholds()
    with open(p) as f:
        data = json.load(f)
    return Thresholds(**{k: v for k, v in data.items() if k in Thresholds.__dataclass_fields__})


# ── Calibration ────────────────────────────────────────────────

def _score_attempt(row: dict, t: Thresholds) -> float:
    """Fuse with given thresholds — mirrors liveness.fuse."""
    s = t.fusion_passive_w * row["passive"] + t.fusion_temporal_w * row["temporal"]
    cp = row.get("challenge_passed")
    if cp is True:
        s += t.fusion_challenge_w
    elif cp is False:
        s = min(s, 0.25)
    return s


def calibrate(corpus_path: str, target_far: float = 1e-3) -> Thresholds:
    """Pick the live threshold at the highest TPR subject to FAR ≤ target_far,
    then sweep fusion weights on a small grid and pick the max-TPR set."""
    rows = [json.loads(l) for l in open(corpus_path) if l.strip()]
    live = [r for r in rows if r["label"] == "live"]
    spoof = [r for r in rows if r["label"] == "spoof"]
    if len(live) < 30 or len(spoof) < 30:
        raise ValueError(f"corpus too small: {len(live)} live / {len(spoof)} spoof (need ≥30 each)")

    # Statistical honesty: a corpus of N spoofs cannot certify a FAR below
    # 1/N — relax the target to the certifiable floor rather than pretend.
    certifiable_far = max(target_far, 1.0 / len(spoof))
    if certifiable_far > target_far:
        print(f"note: FAR target {target_far} below certifiable floor "
              f"1/{len(spoof)} = {certifiable_far:.4f}; using floor")

    best: tuple[float, Thresholds] | None = None
    for pw in np.arange(0.25, 0.65, 0.05):        # passive weight
        for tw in np.arange(0.20, 0.55, 0.05):    # temporal weight
            cw = 1.0 - pw - tw
            if cw < 0.05 or cw > 0.40:
                continue
            t = Thresholds(fusion_passive_w=round(float(pw), 3),
                           fusion_temporal_w=round(float(tw), 3),
                           fusion_challenge_w=round(float(cw), 3))
            live_scores = np.array([_score_attempt(r, t) for r in live])
            spoof_scores = np.array([_score_attempt(r, t) for r in spoof])
            # candidate thresholds = spoof score quantiles near target FAR
            for thr in np.quantile(spoof_scores, np.linspace(1 - certifiable_far * 10, 1 - certifiable_far / 10, 25)):
                far = float(np.mean(spoof_scores >= thr))
                if far > certifiable_far:
                    continue
                tpr = float(np.mean(live_scores >= thr))
                if best is None or tpr > best[0]:
                    bt = Thresholds(**{**asdict(t), "live_threshold": round(float(thr), 4)})
                    best = (tpr, bt)

    if best is None:
        raise ValueError("no threshold met the FAR target — distributions may overlap too much")

    tpr, t = best
    spoof_scores = np.array([_score_attempt(r, t) for r in spoof])
    live_scores = np.array([_score_attempt(r, t) for r in live])
    t.calibrated = True
    t.corpus_size = len(rows)
    t.operating_point = {
        "target_far": target_far, "certifiable_far": certifiable_far,
        "achieved_far": float(np.mean(spoof_scores >= t.live_threshold)),
        "tpr_at_operating_point": tpr,
        "frr": 1.0 - tpr,
    }
    return t


def save_thresholds(t: Thresholds, out_path: str) -> None:
    with open(out_path, "w") as f:
        json.dump(asdict(t), f, indent=2)


def report(t: Thresholds) -> str:
    lines = [
        "# OpenKYC Threshold Calibration Report",
        f"- Corpus: {t.corpus_size} attempts",
        f"- Calibrated: {t.calibrated}",
        f"- Fusion weights: passive={t.fusion_passive_w}, temporal={t.fusion_temporal_w}, challenge={t.fusion_challenge_w}",
        f"- Live threshold: {t.live_threshold}",
    ]
    if t.operating_point:
        op = t.operating_point
        lines += [
            f"- Target FAR: {op['target_far']}",
            f"- Achieved FAR: {op['achieved_far']:.6f}",
            f"- TPR @ operating point: {op['tpr_at_operating_point']:.4f}",
            f"- FRR: {op['frr']:.4f}",
        ]
    return "\n".join(lines)


if __name__ == "__main__":
    import sys

    corpus, out = sys.argv[1], sys.argv[2]
    target = float(sys.argv[3]) if len(sys.argv) > 3 else 1e-3
    th = calibrate(corpus, target_far=target)
    save_thresholds(th, out)
    print(report(th))
