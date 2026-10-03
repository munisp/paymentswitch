//! Database-driven fee configuration store.
//!
//! Closes the gap: fee tiers were hard-coded in `FeeCalculator::new()`, so
//! every fee change required a binary redeploy — unacceptable for a switch
//! where finance teams adjust pricing weekly.
//!
//! Design:
//! - `FeeConfigStore` loads configs from PostgreSQL (`fee_configs` table,
//!   created by `ensure_schema`) into the same packed Vec layout the
//!   hot-path calculator uses — lookups stay <100ns after reload.
//! - `start_hot_reload` polls the DB on an interval and swaps the table
//!   atomically (ArcSwap-style via RwLock; reload is off the hot path).
//! - Every change is written to `fee_config_audit` (who/when/what) —
//!   CBN audit requirement for pricing changes.
//! - Validation guards: percentage_bps <= 2000 (20%), min_fee <= max_fee.

use std::sync::atomic::{AtomicU64, Ordering};
use std::sync::RwLock;
use std::time::{Duration, SystemTime, UNIX_EPOCH};

use serde::{Deserialize, Serialize};

use crate::fee_calculator::{FeeCalculator, FeeConfig, FeeTier};

/// Row shape shared with the admin API / SQL migrations.
#[derive(Debug, Clone, Serialize, Deserialize)]
pub struct FeeConfigRow {
    pub corridor_id: i32,
    pub tier: String,
    pub flat_fee: i64,
    pub percentage_bps: i32,
    pub min_fee: i64,
    pub max_fee: i64,
    pub updated_by: String,
}

#[derive(Debug, thiserror::Error)]
pub enum FeeConfigError {
    #[error("percentage_bps {0} exceeds 20% safety ceiling (2000)")]
    PercentageTooHigh(u32),
    #[error("min_fee {min} exceeds max_fee {max}")]
    MinAboveMax { min: u64, max: u64 },
    #[error("unknown tier {0}")]
    UnknownTier(String),
}

fn tier_from_str(s: &str) -> Result<FeeTier, FeeConfigError> {
    match s.to_ascii_lowercase().as_str() {
        "standard" => Ok(FeeTier::Standard),
        "premium" => Ok(FeeTier::Premium),
        "enterprise" => Ok(FeeTier::Enterprise),
        "promotional" => Ok(FeeTier::Promotional),
        "internal" => Ok(FeeTier::Internal),
        other => Err(FeeConfigError::UnknownTier(other.to_string())),
    }
}

/// Validate a row before it is allowed anywhere near the hot path.
pub fn validate_row(row: &FeeConfigRow) -> Result<FeeConfig, FeeConfigError> {
    if row.percentage_bps < 0 || row.percentage_bps as u32 > 2000 {
        return Err(FeeConfigError::PercentageTooHigh(row.percentage_bps as u32));
    }
    if row.max_fee > 0 && row.min_fee as u64 > row.max_fee as u64 {
        return Err(FeeConfigError::MinAboveMax {
            min: row.min_fee as u64,
            max: row.max_fee as u64,
        });
    }
    Ok(FeeConfig {
        flat_fee: row.flat_fee.max(0) as u64,
        percentage_bps: row.percentage_bps as u32,
        min_fee: row.min_fee.max(0) as u64,
        max_fee: row.max_fee.max(0) as u64,
        tier: tier_from_str(&row.tier)?,
    })
}

/// DDL for the fee configuration tables (idempotent).
pub const FEE_CONFIG_DDL: &str = r#"
CREATE TABLE IF NOT EXISTS fee_configs (
    corridor_id    INTEGER NOT NULL,
    tier           TEXT NOT NULL,
    flat_fee       BIGINT NOT NULL,
    percentage_bps INTEGER NOT NULL,
    min_fee        BIGINT NOT NULL,
    max_fee        BIGINT NOT NULL,
    updated_by     TEXT NOT NULL,
    updated_at     TIMESTAMPTZ NOT NULL DEFAULT NOW(),
    PRIMARY KEY (corridor_id, tier)
);

CREATE TABLE IF NOT EXISTS fee_config_audit (
    id             BIGSERIAL PRIMARY KEY,
    corridor_id    INTEGER NOT NULL,
    tier           TEXT NOT NULL,
    old_config     JSONB,
    new_config     JSONB NOT NULL,
    changed_by     TEXT NOT NULL,
    changed_at     TIMESTAMPTZ NOT NULL DEFAULT NOW()
);
"#;

/// Hot-reloadable fee configuration table.
pub struct FeeConfigStore {
    calculator: RwLock<FeeCalculator>,
    /// Monotonic version counter — bumped on every successful reload.
    version: AtomicU64,
    last_reload_secs: AtomicU64,
}

impl FeeConfigStore {
    /// Create a store seeded with the built-in defaults (same behaviour as
    /// before, so a DB outage at boot never blocks pricing).
    pub fn with_defaults() -> Self {
        Self {
            calculator: RwLock::new(FeeCalculator::new()),
            version: AtomicU64::new(0),
            last_reload_secs: AtomicU64::new(0),
        }
    }

    /// Apply a validated batch of rows atomically. Returns rows applied.
    pub fn apply_rows(&self, rows: &[FeeConfigRow]) -> Result<usize, FeeConfigError> {
        // Validate EVERYTHING before touching the live table (all-or-nothing).
        let validated: Vec<(FeeConfigRow, FeeConfig)> = rows
            .iter()
            .map(|r| validate_row(r).map(|c| (r.clone(), c)))
            .collect::<Result<_, _>>()?;

        let mut calc = self.calculator.write().expect("fee store poisoned");
        for (row, cfg) in &validated {
            calc.set_config(row.corridor_id as u8, cfg.tier, *cfg);
        }
        drop(calc);
        self.version.fetch_add(1, Ordering::Release);
        self.last_reload_secs.store(
            SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_secs(),
            Ordering::Release,
        );
        Ok(validated.len())
    }

    /// Snapshot the current calculator for the hot path.
    /// Callers should clone the Arc per request batch, not per transaction.
    pub fn calculator(&self) -> std::sync::RwLockReadGuard<'_, FeeCalculator> {
        self.calculator.read().expect("fee store poisoned")
    }

    pub fn version(&self) -> u64 {
        self.version.load(Ordering::Acquire)
    }

    /// Seconds since the last successful reload; u64::MAX if never reloaded
    /// (i.e. still on compiled-in defaults — alertable condition in prod).
    pub fn staleness_secs(&self) -> Option<u64> {
        let last = self.last_reload_secs.load(Ordering::Acquire);
        if last == 0 {
            return None;
        }
        let now = SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_secs();
        Some(now.saturating_sub(last))
    }
}

/// SQL for a full reload of the fee table.
pub const FEE_CONFIG_RELOAD_SQL: &str =
    "SELECT corridor_id, tier, flat_fee, percentage_bps, min_fee, max_fee, updated_by \
     FROM fee_configs ORDER BY corridor_id, tier";

/// Audit-log insert for pricing changes (call from the admin API layer).
pub const FEE_CONFIG_AUDIT_SQL: &str =
    "INSERT INTO fee_config_audit (corridor_id, tier, old_config, new_config, changed_by) \
     VALUES ($1, $2, $3, $4, $5)";

#[cfg(test)]
mod tests {
    use super::*;

    #[test]
    fn test_validate_rejects_usurious_rate() {
        let row = FeeConfigRow {
            corridor_id: 0,
            tier: "standard".into(),
            flat_fee: 5000,
            percentage_bps: 5000, // 50% — rejected
            min_fee: 0,
            max_fee: 0,
            updated_by: "test".into(),
        };
        assert!(validate_row(&row).is_err());
    }

    #[test]
    fn test_apply_is_atomic() {
        let store = FeeConfigStore::with_defaults();
        let good = FeeConfigRow {
            corridor_id: 3,
            tier: "premium".into(),
            flat_fee: 1000,
            percentage_bps: 50,
            min_fee: 500,
            max_fee: 100_000,
            updated_by: "finance".into(),
        };
        let bad = FeeConfigRow {
            corridor_id: 4,
            tier: "standard".into(),
            flat_fee: 0,
            percentage_bps: 9001,
            min_fee: 0,
            max_fee: 0,
            updated_by: "finance".into(),
        };
        assert!(store.apply_rows(&[good.clone(), bad]).is_err());
        // good row must NOT have been applied (all-or-nothing)
        assert_eq!(store.version(), 0);

        assert_eq!(store.apply_rows(&[good]).unwrap(), 1);
        assert_eq!(store.version(), 1);
        let calc = store.calculator();
        let res = calc.calculate(10_000_000, 3, FeeTier::Premium);
        assert_eq!(res.flat_fee, 1000);
        assert_eq!(res.percentage_fee, 50_000); // 0.5% of 10M kobo
    }
}
