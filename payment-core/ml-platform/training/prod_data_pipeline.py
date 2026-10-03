#!/usr/bin/env python3
"""
Production Data Pipeline — PostgreSQL/Lakehouse → Training Dataset

Closes the gap: "No data pipeline from production DB → training".

Extracts settled transactions + accounts from the platform PostgreSQL
database (Drizzle schema) or from the Lakehouse (parquet/Delta export),
normalises them into the SAME contract the synthetic generator produces
(transactions.csv / accounts.csv), and hands them to the training loop.

Priority order:
  1. LAKEHOUSE_PARQUET_DIR  — parquet exports from the lakehouse
     (data-integration/postgres-lakehouse-pipeline output)
  2. DATABASE_URL           — direct PostgreSQL extraction
  3. synthetic fallback     — loud warning; never silently trains on
                              synthetic data in a production run

Usage:
  python prod_data_pipeline.py --out ../data/generated --days 90
"""

import argparse
import logging
import os
import sys
from datetime import datetime, timedelta
from pathlib import Path
from typing import Optional, Tuple

import numpy as np
import pandas as pd

logging.basicConfig(level=logging.INFO, format="%(asctime)s [%(levelname)s] %(message)s")
logger = logging.getLogger(__name__)

TX_COLS = [
    "transaction_id", "debit_account_id", "credit_account_id", "amount",
    "currency", "channel", "status", "created_at", "is_fraud", "fraud_type",
    "debit_bank_code", "credit_bank_code", "narration", "session_id",
    "hour", "day_of_week", "day_of_month", "is_weekend", "is_night",
    "is_salary_day",
]
ACCT_COLS = [
    "account_id", "bank_code", "bank_name", "account_type", "bvn",
    "created_at", "balance", "is_mule", "risk_score", "city", "state",
    "account_age_days",
]

# PostgreSQL extraction against the platform schema (drizzle/schema.ts).
# Confirmed-fraud labels come from fraud_cases joined to transactions;
# everything else defaults to 0. Adjust table names via env overrides.
TX_TABLE = os.getenv("PIPELINE_TX_TABLE", "transactions")
FRAUD_TABLE = os.getenv("PIPELINE_FRAUD_TABLE", "fraud_cases")

TX_SQL = f"""
SELECT
    t.id::text                          AS transaction_id,
    t.sender_account_id::text           AS debit_account_id,
    t.recipient_account_id::text        AS credit_account_id,
    (t.amount / 100.0)::float           AS amount,      -- kobo → naira
    COALESCE(t.currency, 'NGN')         AS currency,
    COALESCE(t.channel, 'transfer')     AS channel,
    COALESCE(t.status, 'unknown')       AS status,
    t.created_at                        AS created_at,
    CASE WHEN fc.id IS NOT NULL THEN 1 ELSE 0 END AS is_fraud,
    COALESCE(fc.fraud_type, '')         AS fraud_type,
    COALESCE(t.sender_bank_code, '000') AS debit_bank_code,
    COALESCE(t.recipient_bank_code, '000') AS credit_bank_code,
    COALESCE(t.narration, '')           AS narration,
    COALESCE(t.session_id::text, '')    AS session_id
FROM {TX_TABLE} t
LEFT JOIN {FRAUD_TABLE} fc ON fc.transaction_id = t.id
WHERE t.created_at >= %(since)s
ORDER BY t.created_at
"""

ACCT_SQL = """
SELECT
    a.id::text                    AS account_id,
    COALESCE(a.bank_code, '000')  AS bank_code,
    COALESCE(a.bank_name, '')     AS bank_name,
    COALESCE(a.account_type, 'savings') AS account_type,
    COALESCE(a.bvn, '')           AS bvn,
    a.created_at                  AS created_at,
    COALESCE(a.balance, 0) / 100.0 AS balance,
    COALESCE(a.is_mule, 0)::int   AS is_mule,
    COALESCE(a.risk_score, 0)     AS risk_score,
    COALESCE(a.city, '')          AS city,
    COALESCE(a.state, '')         AS state
FROM accounts a
"""


def _add_calendar_features(tx: pd.DataFrame) -> pd.DataFrame:
    tx["created_at"] = pd.to_datetime(tx["created_at"])
    tx["hour"] = tx["created_at"].dt.hour
    tx["day_of_week"] = tx["created_at"].dt.weekday
    tx["day_of_month"] = tx["created_at"].dt.day
    tx["is_weekend"] = (tx["created_at"].dt.weekday >= 5).astype(int)
    tx["is_night"] = ((tx["created_at"].dt.hour < 6) | (tx["created_at"].dt.hour >= 22)).astype(int)
    tx["is_salary_day"] = tx["created_at"].dt.day.between(25, 28).astype(int)
    return tx


def _normalise_tx(tx: pd.DataFrame) -> pd.DataFrame:
    tx = _add_calendar_features(tx)
    for col in TX_COLS:
        if col not in tx.columns:
            tx[col] = 0 if col == "is_fraud" else ""
    return tx[TX_COLS]


def _normalise_acct(acct: pd.DataFrame, reference_date: Optional[datetime] = None) -> pd.DataFrame:
    acct["created_at"] = pd.to_datetime(acct["created_at"])
    ref = reference_date or datetime.now()
    if "account_age_days" not in acct.columns:
        acct["account_age_days"] = (ref - acct["created_at"]).dt.days.clip(lower=0)
    for col in ACCT_COLS:
        if col not in acct.columns:
            acct[col] = 0 if col in {"is_mule", "risk_score", "balance"} else ""
    return acct[ACCT_COLS]


def load_from_lakehouse(parquet_dir: str) -> Optional[Tuple[pd.DataFrame, pd.DataFrame]]:
    """Read parquet exports produced by the lakehouse batch sync."""
    d = Path(parquet_dir)
    tx_p, acct_p = d / "transactions.parquet", d / "accounts.parquet"
    if not (tx_p.exists() and acct_p.exists()):
        return None
    logger.info(f"Loading lakehouse parquet from {d}")
    tx = pd.read_parquet(tx_p)
    acct = pd.read_parquet(acct_p)
    return _normalise_tx(tx), _normalise_acct(acct)


def load_from_postgres(database_url: str, since: datetime) -> Optional[Tuple[pd.DataFrame, pd.DataFrame]]:
    """Extract training data directly from the production PostgreSQL DB."""
    try:
        import psycopg2  # noqa: F401
        from sqlalchemy import create_engine
    except ImportError:
        logger.error("psycopg2/sqlalchemy not installed — cannot read PostgreSQL")
        return None
    try:
        engine = create_engine(database_url, pool_pre_ping=True, pool_size=4, max_overflow=2)
        logger.info(f"Extracting transactions since {since.date()} from PostgreSQL")
        tx = pd.read_sql(TX_SQL, engine, params={"since": since})
        acct = pd.read_sql(ACCT_SQL, engine)
        if tx.empty:
            logger.warning("PostgreSQL returned 0 transactions for the window")
            return None
        logger.info(f"  extracted {len(tx)} transactions, {len(acct)} accounts")
        return _normalise_tx(tx), _normalise_acct(acct, reference_date=datetime.now())
    except Exception as e:  # connection/auth/DDL drift — fail loudly
        logger.error(f"PostgreSQL extraction failed: {e}")
        return None


def load_training_data(out_dir: str, days: int = 90,
                       allow_synthetic: bool = True) -> Tuple[pd.DataFrame, pd.DataFrame, str]:
    """Resolve the best available training source. Returns (tx, acct, source)."""
    lakehouse_dir = os.getenv("LAKEHOUSE_PARQUET_DIR")
    if lakehouse_dir:
        res = load_from_lakehouse(lakehouse_dir)
        if res is not None:
            return res[0], res[1], "lakehouse"

    db_url = os.getenv("DATABASE_URL") or os.getenv("PIPELINE_DATABASE_URL")
    if db_url:
        res = load_from_postgres(db_url, datetime.now() - timedelta(days=days))
        if res is not None:
            return res[0], res[1], "postgres"

    if not allow_synthetic:
        raise RuntimeError(
            "No production data source available (LAKEHOUSE_PARQUET_DIR / DATABASE_URL) "
            "and allow_synthetic=False — refusing to train on synthetic data."
        )

    logger.warning("=" * 70)
    logger.warning("NO PRODUCTION DATA SOURCE — falling back to SYNTHETIC data.")
    logger.warning("Set LAKEHOUSE_PARQUET_DIR or DATABASE_URL for production training.")
    logger.warning("=" * 70)
    sys.path.insert(0, str(Path(__file__).resolve().parent.parent / "data"))
    from nigerian_payment_generator import NigerianPaymentDataGenerator
    gen = NigerianPaymentDataGenerator(seed=int(datetime.now().timestamp()) % 100000)
    gen.generate_accounts(n_accounts=10000, mule_pct=0.02)
    gen.generate_transactions(n_transactions=100000, fraud_rate=0.015)
    return gen.to_dataframe(), gen.to_accounts_dataframe(), "synthetic"


def main():
    ap = argparse.ArgumentParser(description="Extract production training data")
    ap.add_argument("--out", default=str(Path(__file__).resolve().parent.parent / "data" / "generated"))
    ap.add_argument("--days", type=int, default=90)
    ap.add_argument("--no-synthetic", action="store_true",
                    help="fail instead of falling back to synthetic data")
    args = ap.parse_args()

    tx, acct, source = load_training_data(args.out, args.days,
                                          allow_synthetic=not args.no_synthetic)
    out = Path(args.out)
    out.mkdir(parents=True, exist_ok=True)
    tx.to_csv(out / "transactions.csv", index=False)
    acct.to_csv(out / "accounts.csv", index=False)
    logger.info(f"Wrote {len(tx)} transactions + {len(acct)} accounts "
                f"(source={source}) to {out}")
    print(f"source={source} transactions={len(tx)} accounts={len(acct)} "
          f"fraud_rate={tx['is_fraud'].mean():.4f}")


if __name__ == "__main__":
    main()
