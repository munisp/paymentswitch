//! FX pricing engine — fixed-point (1e9) rate quotes with spread, TTL and
//! staleness enforcement. Consumed by the Go eNaira bridge (`FxQuoter`) and
//! corridor service (`FxRateProvider`) over HTTP.
//!
//! Design rules (mirrored by the Go side):
//!   * All rates are scaled by 1e9 and carried as i128 internally.
//!   * Conversion NEVER uses floats: to_amount = amount * rate / 1e9 (i128,
//!     saturating at i64::MAX on overflow).
//!   * A quote is only usable while `now - fetched_at <= ttl`.
//!   * Unknown pairs fail closed with an error — never a fabricated rate.

use std::collections::HashMap;
use std::sync::RwLock;
use std::time::{Duration, SystemTime};

pub const SCALE: i128 = 1_000_000_000; // 1e9 fixed-point scale

#[derive(Clone, Debug)]
pub struct Quote {
    pub from: String,
    pub to: String,
    /// Rate scaled by 1e9 (fits i64 for realistic FX).
    pub rate_scaled: i64,
    pub fetched_at: SystemTime,
    pub ttl: Duration,
}

impl Quote {
    pub fn fresh(&self, now: SystemTime) -> bool {
        now.duration_since(self.fetched_at)
            .map(|d| d <= self.ttl)
            .unwrap_or(false)
    }

    /// Convert `amount` (minor units, e.g. kobo) at this rate. Saturates at
    /// i64::MAX; callers treat saturation as a hard error upstream.
    ///
    /// Freshness is enforced HERE, at spend time: returns `None` if the quote
    /// is stale at the moment of the call. Callers must treat `None` as a
    /// hard failure (fail closed) and re-quote.
    pub fn convert(&self, amount: i64) -> Option<i64> {
        if !self.fresh(SystemTime::now()) {
            return None;
        }
        let v = (amount as i128) * (self.rate_scaled as i128) / SCALE;
        if v > i64::MAX as i128 {
            Some(i64::MAX)
        } else if v < 0 {
            Some(0)
        } else {
            Some(v as i64)
        }
    }
}

/// A source rate as published by an upstream venue (CBN, PAPSS, ...).
#[derive(Clone, Debug)]
pub struct SourceRate {
    pub mid_scaled: i64,
    /// When the pusher ingested the rate into this engine (audit only).
    pub updated_at: SystemTime,
    /// When the upstream venue PUBLISHED the rate. Staleness is measured
    /// against this, never against ingestion time — a pusher that batches or
    /// retries must not be able to resurrect an old rate.
    pub published_at: SystemTime,
    /// Max age before the source is considered stale and quotes are refused.
    pub max_age: Duration,
}

pub struct PricingEngine {
    sources: RwLock<HashMap<(String, String), SourceRate>>,
    /// Spread in basis points applied symmetrically around mid.
    spread_bps: u32,
    /// TTL granted to issued quotes.
    quote_ttl: Duration,
}

impl PricingEngine {
    pub fn new(spread_bps: u32, quote_ttl: Duration) -> Self {
        Self {
            sources: RwLock::new(HashMap::new()),
            spread_bps,
            quote_ttl,
        }
    }

    /// Ingest a source rate. `published_at` is the upstream venue's
    /// publication timestamp; staleness is enforced against it.
    pub fn update_rate(
        &self,
        from: &str,
        to: &str,
        mid_scaled: i64,
        max_age: Duration,
        published_at: SystemTime,
    ) {
        let key = (from.to_ascii_uppercase(), to.to_ascii_uppercase());
        self.sources.write().unwrap().insert(
            key,
            SourceRate {
                mid_scaled,
                updated_at: SystemTime::now(),
                published_at,
                max_age,
            },
        );
    }

    /// Issue a quote for the pair. Fails closed if the pair is unknown or the
    /// source rate is stale. Inverse pairs are derived as 1e18/mid.
    pub fn quote(&self, from: &str, to: &str) -> Result<Quote, QuoteError> {
        let from = from.to_ascii_uppercase();
        let to = to.to_ascii_uppercase();
        if from == to {
            return Ok(self.make_quote(from, to, SCALE as i64, Duration::ZERO));
        }
        let sources = self.sources.read().unwrap();
        let (mid, published_at, max_age) = match sources.get(&(from.clone(), to.clone())) {
            Some(s) => (s.mid_scaled as i128, s.published_at, s.max_age),
            None => match sources.get(&(to.clone(), from.clone())) {
                Some(s) => (
                    SCALE * SCALE / s.mid_scaled as i128,
                    s.published_at,
                    s.max_age,
                ),
                None => return Err(QuoteError::UnknownPair),
            },
        };
        // Staleness is measured from PUBLICATION, not ingestion.
        let staleness = SystemTime::now()
            .duration_since(published_at)
            .unwrap_or(Duration::ZERO);
        if staleness > max_age {
            return Err(QuoteError::StaleSource);
        }
        // Sell side: taker pays mid * (1 + spread/2).
        let half_spread = self.spread_bps as i128 / 2;
        let rate = mid * (10_000 + half_spread) / 10_000;
        Ok(self.make_quote(from, to, rate as i64, staleness))
    }

    fn make_quote(&self, from: String, to: String, rate: i64, _age: Duration) -> Quote {
        Quote {
            from,
            to,
            rate_scaled: rate,
            fetched_at: SystemTime::now(),
            ttl: self.quote_ttl,
        }
    }
}

#[derive(Debug, PartialEq)]
pub enum QuoteError {
    UnknownPair,
    StaleSource,
}

#[cfg(test)]
mod tests {
    use super::*;

    fn engine() -> PricingEngine {
        // 1 USD = 1600.00 NGN -> scaled 1_600_000_000_000 ... but rates here
        // are "units of `to` per 1 `from`" scaled 1e9: 1600.0 * 1e9.
        let e = PricingEngine::new(20, Duration::from_secs(30)); // 20bps
        e.update_rate(
            "USD",
            "NGN",
            1_600_000_000_000,
            Duration::from_secs(60),
            SystemTime::now(),
        );
        e
    }

    #[test]
    fn quotes_with_spread() {
        let q = engine().quote("USD", "NGN").unwrap();
        // mid 1.6e12, +10bps half-spread -> *1.001
        assert_eq!(q.rate_scaled, 1_601_600_000_000);
    }

    #[test]
    fn converts_fixed_point() {
        let q = engine().quote("USD", "NGN").unwrap();
        // 100_00 minor USD (=$100.00) -> 160_160_00 kobo
        assert_eq!(q.convert(10_000), Some(16_016_000));
    }

    #[test]
    fn inverse_pair_derived() {
        let q = engine().quote("NGN", "USD").unwrap();
        // inverse of 1.6e12 scaled = 625_000 (0.000625 USD per NGN) * spread
        let expected = 1_000_000_000i128 * 1_000_000_000 / 1_600_000_000_000 * 10_010 / 10_000;
        assert_eq!(q.rate_scaled, expected as i64);
    }

    #[test]
    fn same_currency_is_parity() {
        let q = engine().quote("NGN", "NGN").unwrap();
        assert_eq!(q.rate_scaled, 1_000_000_000);
        assert_eq!(q.convert(123_456), Some(123_456));
    }

    #[test]
    fn unknown_pair_fails_closed() {
        assert_eq!(
            engine().quote("USD", "ZAR").unwrap_err(),
            QuoteError::UnknownPair
        );
    }

    #[test]
    fn stale_source_refused() {
        let e = PricingEngine::new(0, Duration::from_secs(30));
        e.update_rate(
            "USD",
            "NGN",
            1_600_000_000_000,
            Duration::from_millis(1),
            SystemTime::now(),
        );
        std::thread::sleep(Duration::from_millis(5));
        assert_eq!(
            e.quote("USD", "NGN").unwrap_err(),
            QuoteError::StaleSource
        );
    }

    #[test]
    fn staleness_measured_from_publication_not_ingestion() {
        // Rate ingested RIGHT NOW but published 10 minutes ago with a 5-minute
        // max age must be refused: ingestion time must never resurrect it.
        let e = PricingEngine::new(0, Duration::from_secs(30));
        let published = SystemTime::now() - Duration::from_secs(600);
        e.update_rate(
            "USD",
            "NGN",
            1_600_000_000_000,
            Duration::from_secs(300),
            published,
        );
        assert_eq!(
            e.quote("USD", "NGN").unwrap_err(),
            QuoteError::StaleSource
        );
        // Same mid published now is accepted.
        e.update_rate(
            "USD",
            "NGN",
            1_600_000_000_000,
            Duration::from_secs(300),
            SystemTime::now(),
        );
        assert!(e.quote("USD", "NGN").is_ok());
    }

    #[test]
    fn quote_ttl_expires() {
        let e = PricingEngine::new(0, Duration::from_millis(1));
        e.update_rate(
            "USD",
            "NGN",
            1_600_000_000_000,
            Duration::from_secs(60),
            SystemTime::now(),
        );
        let q = e.quote("USD", "NGN").unwrap();
        std::thread::sleep(Duration::from_millis(5));
        assert!(!q.fresh(SystemTime::now()));
    }

    #[test]
    fn convert_refuses_stale_quote_at_call_time() {
        let e = PricingEngine::new(0, Duration::from_millis(1));
        e.update_rate(
            "USD",
            "NGN",
            1_600_000_000_000,
            Duration::from_secs(60),
            SystemTime::now(),
        );
        let q = e.quote("USD", "NGN").unwrap();
        std::thread::sleep(Duration::from_millis(5));
        // Quote TTL expired between issuance and spend -> fail closed.
        assert_eq!(q.convert(10_000), None);
    }

    #[test]
    fn conversion_saturates_not_overflows() {
        let q = Quote {
            from: "A".into(),
            to: "B".into(),
            rate_scaled: i64::MAX,
            fetched_at: SystemTime::now(),
            ttl: Duration::from_secs(60),
        };
        assert_eq!(q.convert(i64::MAX), Some(i64::MAX));
    }
}
