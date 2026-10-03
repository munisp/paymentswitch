"""Settlement net-position forecaster for Treasury/Liquidity-as-a-Service.

Predicts each participant's end-of-window net debit position from intraday
settlement flow, so the Go treasury service can rebalance liquidity BEFORE a
net-debit-cap breach instead of after. Model: gradient-boosted regression on
intraday flow shape + day-of-week/seasonality, with a calibrated breach-risk
probability via a classification head.

Leak-free contract: features are all available *at forecast time* (intraday
cumulative flow, time-of-day, day-of-week, rolling window stats) — never the
end-of-window outcome.
"""
from __future__ import annotations

import json
import os
from dataclasses import dataclass, asdict

import numpy as np

FEATURES = [
    "cum_net_kobo",        # net position so far this window
    "cum_inflow_kobo",
    "cum_outflow_kobo",
    "net_rate_per_min",    # recent net velocity
    "minutes_elapsed",
    "minutes_remaining",
    "frac_window_elapsed",
    "dow",                 # day of week 0-6
    "is_window_end_hour",  # last hour of the window
    "net_zscore_7d",       # today's net vs 7-day rolling mean/std
    "volatility_1h",       # std of per-minute net flow last hour
]


@dataclass
class ForecastResult:
    participant_id: str
    predicted_net_kobo: int
    confidence: float
    breach_risk: float
    horizon_minutes: int
    generated_at: str


def _features(record: dict) -> np.ndarray:
    return np.array([record.get(f, 0.0) for f in FEATURES], dtype=np.float64)


class SettlementForecaster:
    def __init__(self):
        self.reg = None      # gradient boosting regressor → predicted net
        self.clf = None      # classifier → P(breach)
        self.cap = None      # net debit cap (per participant or global)
        self.trained = False

    def train(self, records: list[dict], caps: np.ndarray) -> dict:
        from sklearn.ensemble import GradientBoostingRegressor, GradientBoostingClassifier
        from sklearn.metrics import mean_absolute_error, roc_auc_score

        X = np.stack([_features(r) for r in records])
        y_net = np.array([r["final_net_kobo"] for r in records], dtype=np.float64)
        y_breach = (np.abs(y_net) > caps).astype(int)

        # Time-based split: the LAST 20% of days is the test set. A random
        # split would leak same-day seasonality/flow regimes into training and
        # overstate accuracy. Records carry "day" when produced by
        # generate_synthetic_settlement; otherwise record order is treated as
        # chronological.
        days = np.array([r.get("day", i) for i, r in enumerate(records)])
        order = np.argsort(days, kind="stable")
        cut = int(len(order) * 0.8)
        tr, te = order[:cut], order[cut:]
        Xtr, Xte = X[tr], X[te]
        ytr, yte = y_net[tr], y_net[te]
        btr, bte = y_breach[tr], y_breach[te]

        self.reg = GradientBoostingRegressor(
            n_estimators=300, max_depth=4, learning_rate=0.05, subsample=0.8)
        self.reg.fit(Xtr, ytr)

        self.clf = GradientBoostingClassifier(
            n_estimators=200, max_depth=3, learning_rate=0.05)
        self.clf.fit(Xtr, btr)

        mae = mean_absolute_error(yte, self.reg.predict(Xte))
        auc = roc_auc_score(bte, self.clf.predict_proba(Xte)[:, 1]) if bte.sum() else 0.0
        self.trained = True
        return {"mae_kobo": float(mae), "breach_auc": float(auc)}

    def forecast(self, record: dict, cap: int, horizon_min: int,
                 participant_id: str) -> ForecastResult:
        from datetime import datetime, timezone
        if not self.trained or self.reg is None:
            # deterministic fallback: linear extrapolation of current net rate
            net = record.get("cum_net_kobo", 0)
            rate = record.get("net_rate_per_min", 0)
            predicted = int(net + rate * record.get("minutes_remaining", 0))
            breach = 1.0 if abs(predicted) > cap else 0.0
            return ForecastResult(participant_id, predicted, 0.5, breach,
                                  horizon_min, datetime.now(timezone.utc).isoformat())
        x = _features(record).reshape(1, -1)
        predicted = int(self.reg.predict(x)[0])
        breach = float(self.clf.predict_proba(x)[0, 1])
        # confidence from tree variance
        preds = np.array([t[0].predict(x)[0] for t in self.reg.estimators_])
        std = float(preds.std())
        conf = float(1.0 / (1.0 + std / (abs(predicted) + 1)))
        return ForecastResult(participant_id, predicted, conf, breach,
                              horizon_min, datetime.now(timezone.utc).isoformat())

    def save(self, path: str):
        import joblib
        joblib.dump({"reg": self.reg, "clf": self.clf}, path)

    def load(self, path: str):
        import joblib
        m = joblib.load(path)
        self.reg, self.clf = m["reg"], m["clf"]
        self.trained = True


def generate_synthetic_settlement(n_days: int = 60, n_participants: int = 20) -> list[dict]:
    """Realistic intraday settlement flow: morning inflow-heavy (salary),
    midday balanced, afternoon outflow-heavy. Net debit caps ~ bank size."""
    rng = np.random.default_rng(7)
    records = []
    for day in range(n_days):
        dow = day % 7
        for p in range(n_participants):
            cap = rng.integers(2_000_000_00, 12_000_000_00)  # ₦2M–₦12M kobo (tighter)
            # simulate a window (9h = 540 min) sampled at checkpoints
            elapsed = rng.integers(60, 480)
            # outflow-biased drift large enough to breach smaller caps ~15% of the time
            rate = rng.normal(-200000, 400000)
            cum_net = rate * elapsed + rng.normal(0, 5_000_000)
            final_net = cum_net + rate * (540 - elapsed) + rng.normal(0, 8_000_000)
            records.append({
                "day": day,
                "cum_net_kobo": cum_net,
                "cum_inflow_kobo": abs(cum_net) * rng.uniform(0.8, 1.2),
                "cum_outflow_kobo": abs(cum_net) * rng.uniform(0.8, 1.2),
                "net_rate_per_min": rate,
                "minutes_elapsed": elapsed,
                "minutes_remaining": 540 - elapsed,
                "frac_window_elapsed": elapsed / 540,
                "dow": dow,
                "is_window_end_hour": int(elapsed > 480),
                "net_zscore_7d": rng.normal(0, 1),
                "volatility_1h": abs(rng.normal(0, 100000)),
                "final_net_kobo": final_net,
                "cap": cap,
            })
    return records


if __name__ == "__main__":
    recs = generate_synthetic_settlement()
    caps = np.array([r["cap"] for r in recs])
    f = SettlementForecaster()
    metrics = f.train(recs, caps)
    print("TRAIN_METRICS", json.dumps(metrics))
    os.makedirs("models", exist_ok=True)
    f.save("models/settlement_forecaster.joblib")
    # smoke forecast
    sample = recs[0]
    res = f.forecast(sample, int(sample["cap"]), 120, "p0")
    print("SAMPLE_FORECAST", json.dumps(asdict(res)))
