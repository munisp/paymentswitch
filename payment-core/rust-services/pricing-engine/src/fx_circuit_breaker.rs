//! FX rate-source circuit breaker and provider failover.
//!
//! Closes the gap: the pricing engine had no defence against a rate feed
//! going silently stale or a provider failing — quotes could be priced off
//! hours-old rates during an outage (a direct financial-loss vector in FX).
//!
//! Behaviour:
//! - Per-provider health tracking (failures, consecutive failures, last success).
//! - Closed → Open after `failure_threshold` consecutive failures (fail fast).
//! - Open → Half-Open after `open_duration`; one probe success closes it.
//! - `select_provider` returns the healthiest provider for a pair, preferring
//!   the lowest-priority-id healthy provider; falls back through the chain.
//! - `check_rate_fresh` rejects rates older than `max_staleness_secs` even if
//!   their own TTL says valid — TTL alone trusts the producer's clock.

use std::collections::HashMap;
use std::sync::RwLock;
use std::time::{SystemTime, UNIX_EPOCH};

use crate::fx_cache::FxRate;

#[derive(Debug, Clone, Copy, PartialEq, Eq)]
pub enum CircuitState {
    Closed,
    Open,
    HalfOpen,
}

#[derive(Debug, Clone)]
pub struct ProviderHealth {
    pub provider_id: u8,
    pub state: CircuitState,
    pub consecutive_failures: u32,
    pub total_failures: u64,
    pub total_successes: u64,
    pub last_success_epoch: u64,
    pub opened_at_epoch: u64,
}

#[derive(Debug, Clone, Copy)]
pub struct CircuitBreakerConfig {
    /// Consecutive failures before the circuit opens.
    pub failure_threshold: u32,
    /// How long the circuit stays open before a half-open probe (secs).
    pub open_duration_secs: u64,
    /// Hard cap on rate age regardless of the rate's own TTL (secs).
    pub max_staleness_secs: u32,
}

impl Default for CircuitBreakerConfig {
    fn default() -> Self {
        Self {
            failure_threshold: 3,
            open_duration_secs: 30,
            max_staleness_secs: 120, // FX quotes must never ride a >2min-old rate
        }
    }
}

#[derive(Debug, thiserror::Error, PartialEq, Eq)]
pub enum FxError {
    #[error("all providers for the pair are circuit-open or stale")]
    NoHealthyProvider,
    #[error("rate is stale: age {age_secs}s exceeds cap {max_secs}s")]
    StaleRate { age_secs: u64, max_secs: u64 },
}

fn now_epoch() -> u64 {
    SystemTime::now().duration_since(UNIX_EPOCH).unwrap().as_secs()
}

pub struct FxCircuitBreaker {
    config: CircuitBreakerConfig,
    providers: RwLock<HashMap<u8, ProviderHealth>>,
}

impl FxCircuitBreaker {
    pub fn new(config: CircuitBreakerConfig) -> Self {
        Self { config, providers: RwLock::new(HashMap::new()) }
    }

    fn health_mut<'a>(map: &'a mut HashMap<u8, ProviderHealth>, id: u8) -> &'a mut ProviderHealth {
        map.entry(id).or_insert(ProviderHealth {
            provider_id: id,
            state: CircuitState::Closed,
            consecutive_failures: 0,
            total_failures: 0,
            total_successes: 0,
            last_success_epoch: 0,
            opened_at_epoch: 0,
        })
    }

    /// Record a successful fetch/quotes from a provider.
    pub fn record_success(&self, provider_id: u8) {
        let mut map = self.providers.write().expect("cb poisoned");
        let h = Self::health_mut(&mut map, provider_id);
        h.total_successes += 1;
        h.consecutive_failures = 0;
        h.last_success_epoch = now_epoch();
        h.state = CircuitState::Closed;
    }

    /// Record a failed fetch from a provider; may trip the circuit open.
    pub fn record_failure(&self, provider_id: u8) {
        let mut map = self.providers.write().expect("cb poisoned");
        let h = Self::health_mut(&mut map, provider_id);
        h.total_failures += 1;
        h.consecutive_failures += 1;
        if h.consecutive_failures >= self.config.failure_threshold
            && h.state != CircuitState::Open
        {
            h.state = CircuitState::Open;
            h.opened_at_epoch = now_epoch();
        }
    }

    /// Whether a provider may be used right now (Open→HalfOpen transition
    /// happens lazily here, off any lock-critical path).
    pub fn is_available(&self, provider_id: u8) -> bool {
        let mut map = self.providers.write().expect("cb poisoned");
        let h = Self::health_mut(&mut map, provider_id);
        match h.state {
            CircuitState::Closed => true,
            CircuitState::HalfOpen => true,
            CircuitState::Open => {
                if now_epoch().saturating_sub(h.opened_at_epoch)
                    >= self.config.open_duration_secs
                {
                    h.state = CircuitState::HalfOpen;
                    true
                } else {
                    false
                }
            }
        }
    }

    /// Pick the first available provider from the preference chain.
    pub fn select_provider(&self, preference_chain: &[u8]) -> Result<u8, FxError> {
        for &id in preference_chain {
            if self.is_available(id) {
                return Ok(id);
            }
        }
        Err(FxError::NoHealthyProvider)
    }

    /// Reject rates that are older than the hard staleness cap, even when
    /// their own TTL says they are still valid (producer-clock distrust).
    pub fn check_rate_fresh(&self, rate: &FxRate) -> Result<(), FxError> {
        let now = now_epoch();
        let age = now.saturating_sub(rate.timestamp as u64);
        if age > self.config.max_staleness_secs as u64 {
            return Err(FxError::StaleRate {
                age_secs: age,
                max_secs: self.config.max_staleness_secs as u64,
            });
        }
        Ok(())
    }

    /// Snapshot of all provider health for /health endpoints and metrics.
    pub fn snapshot(&self) -> Vec<ProviderHealth> {
        self.providers.read().expect("cb poisoned").values().cloned().collect()
    }
}

#[cfg(test)]
mod tests {
    use super::*;
    use crate::fx_cache::FxRate;

    #[test]
    fn test_circuit_opens_and_half_opens() {
        let cb = FxCircuitBreaker::new(CircuitBreakerConfig {
            failure_threshold: 2,
            open_duration_secs: 0, // immediately eligible for half-open probe
            max_staleness_secs: 60,
        });
        cb.record_failure(0);
        assert!(cb.is_available(0)); // 1 failure < threshold
        cb.record_failure(0);
        // threshold hit → open; with open_duration 0 next check half-opens
        assert!(cb.is_available(0));
        let h = cb.snapshot();
        assert_eq!(h[0].state, CircuitState::HalfOpen);
        cb.record_success(0);
        assert_eq!(cb.snapshot()[0].state, CircuitState::Closed);
    }

    #[test]
    fn test_failover_chain() {
        let cb = FxCircuitBreaker::new(CircuitBreakerConfig {
            failure_threshold: 1,
            open_duration_secs: 3600,
            max_staleness_secs: 60,
        });
        cb.record_failure(0); // provider 0 trips open for an hour
        assert_eq!(cb.select_provider(&[0, 1, 2]).unwrap(), 1);
    }

    #[test]
    fn test_stale_rate_rejected() {
        let cb = FxCircuitBreaker::new(CircuitBreakerConfig {
            max_staleness_secs: 30,
            ..Default::default()
        });
        let mut rate = FxRate::from_f64(1500.0, 1499.0, 1501.0, 3600, 0); // TTL 1h
        assert!(cb.check_rate_fresh(&rate).is_ok());
        rate.timestamp = (now_epoch() - 120) as u32; // but fetched 2min ago
        assert!(matches!(cb.check_rate_fresh(&rate), Err(FxError::StaleRate { .. })));
    }
}
