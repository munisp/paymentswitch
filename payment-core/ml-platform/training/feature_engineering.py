#!/usr/bin/env python3
"""
Leak-Free Behavioural Feature Engineering (fraud-tabular-v2)

Replaces the v1 contract which leaked the ground-truth label
(`sender_is_mule` — the very thing the models are supposed to predict)
into the feature vector, producing meaningless perfect metrics
(GNN accuracy 1.0).

All features below are computable at scoring time from data available
BEFORE the transaction is authorised:
  - transaction attributes (amount, channel, hour, ...)
  - sender/recipient behavioural history (rolling velocity windows)
  - account static attributes (balance, age)

No label-derived column (`is_fraud`, `is_mule`, `fraud_type`) is used.
A guard (`assert_leak_free`) is enforced at training time.
"""

import logging
from typing import List, Tuple

import numpy as np
import pandas as pd

logger = logging.getLogger(__name__)

# Columns that must NEVER appear as model features (ground truth / post-hoc)
FORBIDDEN_FEATURES = {
    "is_fraud", "fraud_type", "is_mule", "sender_is_mule", "recipient_is_mule",
    "risk_score",  # account-level ground-truth risk label in the generator
}

# fraud-tabular-v2 feature contract
FEATURE_COLS_V2: List[str] = [
    # ── transaction attributes ──
    "amount",
    "amount_log",
    "channel_enc",
    "narration_enc",
    "hour",
    "day_of_week",
    "day_of_month",
    "is_weekend",
    "is_night",
    "is_salary_day",
    "is_interbank",
    "round_amount",
    # ── account static ──
    "sender_balance",
    "sender_age",
    "amount_to_balance",
    # ── behavioural velocity (rolling, prior-only) ──
    "sender_tx_count_1h",
    "sender_tx_count_24h",
    "sender_amt_sum_24h",
    "sender_unique_recipients_24h",
    "recipient_fanin_1h",
    "amount_zscore_sender",
]


def assert_leak_free(feature_names: List[str]) -> None:
    """Hard-fail if any forbidden (label-derived) feature is present."""
    bad = FORBIDDEN_FEATURES.intersection(set(feature_names))
    if bad:
        raise ValueError(
            f"LABEL LEAKAGE DETECTED — forbidden features in contract: {sorted(bad)}"
        )


def _rolling_per_group(df: pd.DataFrame, group_col: str, value_col: str,
                       window: str, agg: str) -> np.ndarray:
    """Time-window rolling aggregate per group, aligned to df's row order.

    df must be pre-sorted by [group_col, created_at]. Includes the current
    row — callers subtract the current-row contribution where needed.
    """
    rolled = (
        df.set_index("created_at")
          .groupby(group_col)[value_col]
          .rolling(window)
    )
    if agg == "count":
        s = rolled.count()
    elif agg == "sum":
        s = rolled.sum()
    elif agg == "nunique":
        # rolling has no nunique — approximated by caller via apply path
        raise ValueError("nunique not supported by rolling; use _rolling_nunique")
    else:
        raise ValueError(f"unsupported agg {agg}")
    # MultiIndex (group, created_at) is in group-sorted order == df row order
    return s.values


def _rolling_nunique(df: pd.DataFrame, group_col: str, value_col: str,
                     window: str) -> np.ndarray:
    """Rolling unique-count per group over a time window (prior 24h).

    Implemented with an O(n) two-pointer sweep per group — exact, fast.
    """
    from collections import deque, defaultdict

    result = np.zeros(len(df), dtype=np.float64)
    for _, idx in df.groupby(group_col).indices.items():
        times = df["created_at"].values[idx]
        vals = df[value_col].values[idx]
        window_ns = pd.Timedelta(window).value
        dq = deque()
        counts = defaultdict(int)
        for i in range(len(idx)):
            t, v = times[i], vals[i]
            dq.append((t, v))
            counts[v] += 1
            while dq and t - dq[0][0] > window_ns:
                _, old_v = dq.popleft()
                counts[old_v] -= 1
                if counts[old_v] == 0:
                    del counts[old_v]
            result[idx[i]] = len(counts)
    return result


def add_velocity_features(tx_df: pd.DataFrame) -> pd.DataFrame:
    """Add leak-free behavioural velocity features to a transaction frame.

    Required input columns: transaction_id, debit_account_id,
    credit_account_id, amount, created_at.
    Returns a new DataFrame aligned to the ORIGINAL row order.
    """
    df = tx_df.copy()
    df["_orig_order"] = np.arange(len(df))
    df = df.sort_values(["debit_account_id", "created_at"]).reset_index(drop=True)

    # ── sender velocity (windows include current row → subtract it) ──
    df["sender_tx_count_1h"] = (
        _rolling_per_group(df, "debit_account_id", "amount", "1h", "count") - 1
    )
    df["sender_tx_count_24h"] = (
        _rolling_per_group(df, "debit_account_id", "amount", "24h", "count") - 1
    )
    df["sender_amt_sum_24h"] = (
        _rolling_per_group(df, "debit_account_id", "amount", "24h", "sum") - df["amount"]
    )
    df["sender_unique_recipients_24h"] = (
        _rolling_nunique(df, "debit_account_id", "credit_account_id", "24h") - 1
    )

    # ── recipient fan-in (many-to-one burst, smurfing/mule collection) ──
    df_r = df.sort_values(["credit_account_id", "created_at"]).reset_index(drop=True)
    df_r["recipient_fanin_1h"] = (
        _rolling_per_group(df_r, "credit_account_id", "amount", "1h", "count") - 1
    )
    df = df_r.sort_values(["debit_account_id", "created_at"]).reset_index(drop=True)

    # ── deviation from sender's own history (expanding, prior-only) ──
    g = df.groupby("debit_account_id")["amount"]
    prior_mean = g.transform(lambda s: s.expanding().mean().shift(1))
    prior_std = g.transform(lambda s: s.expanding().std().shift(1))
    df["amount_zscore_sender"] = (
        (df["amount"] - prior_mean) / prior_std.replace(0, np.nan)
    ).fillna(0.0)

    # restore original row order
    df = df.sort_values("_orig_order").drop(columns=["_orig_order"]).reset_index(drop=True)
    for c in ["sender_tx_count_1h", "sender_tx_count_24h", "sender_amt_sum_24h",
              "sender_unique_recipients_24h", "recipient_fanin_1h"]:
        df[c] = df[c].clip(lower=0)
    return df


def add_static_features(tx_df: pd.DataFrame, acct_df: pd.DataFrame) -> pd.DataFrame:
    """Merge leak-free static account attributes + simple transforms."""
    features = tx_df.copy()
    features["amount_log"] = np.log1p(features["amount"])
    features["is_interbank"] = (
        features["debit_bank_code"] != features["credit_bank_code"]
    ).astype(int)
    features["round_amount"] = (features["amount"] % 1000 == 0).astype(int)

    sender_features = acct_df[["account_id", "balance", "account_age_days"]].rename(
        columns={"account_id": "debit_account_id", "balance": "sender_balance",
                 "account_age_days": "sender_age"}
    )
    features = features.merge(sender_features, on="debit_account_id", how="left")
    features["sender_balance"] = features["sender_balance"].fillna(0)
    features["sender_age"] = features["sender_age"].fillna(0)
    features["amount_to_balance"] = (
        features["amount"] / features["sender_balance"].replace(0, np.nan)
    ).fillna(0).clip(upper=100)
    return features


def build_feature_matrix(tx_df: pd.DataFrame, acct_df: pd.DataFrame,
                         le_channel=None, le_narration=None):
    """Full v2 pipeline. Returns (X, y, feature_names, le_channel, le_narration).

    Encoders are fitted when not supplied (training) and reused when
    supplied (inference/validation) so the contract stays stable.
    """
    from sklearn.preprocessing import LabelEncoder

    features = add_static_features(tx_df, acct_df)
    features = add_velocity_features(features)

    if le_channel is None:
        le_channel = LabelEncoder()
        features["channel_enc"] = le_channel.fit_transform(features["channel"])
    else:
        features["channel_enc"] = features["channel"].map(
            {c: i for i, c in enumerate(le_channel.classes_)}).fillna(-1).astype(int)

    if le_narration is None:
        le_narration = LabelEncoder()
        features["narration_enc"] = le_narration.fit_transform(features["narration"])
    else:
        features["narration_enc"] = features["narration"].map(
            {c: i for i, c in enumerate(le_narration.classes_)}).fillna(-1).astype(int)

    for col in FEATURE_COLS_V2:
        features[col] = features[col].fillna(0)

    assert_leak_free(FEATURE_COLS_V2)

    X = features[FEATURE_COLS_V2].values.astype(np.float32)
    y = features["is_fraud"].values.astype(np.int64)
    return X, y, list(FEATURE_COLS_V2), le_channel, le_narration
