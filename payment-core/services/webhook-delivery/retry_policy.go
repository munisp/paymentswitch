package webhook

// Codified webhook retry/backoff policy.
//
// Closes audit finding: "backoff/jitter policy not centrally codified".
// Every endpoint now resolves to an explicit policy; the default is a
// jittered exponential schedule aligned with scheme expectations
// (Stripe-style: minutes → hours → day, max ~24h total, full jitter to
// avoid thundering-herd when a merchant endpoint recovers).

import (
	"math/rand"
	"time"
)

// PlatformRetryPolicy is the platform-standard schedule:
// 8 attempts over ~24h with full jitter applied per attempt. It supersedes
// the legacy DefaultRetryPolicy var (5 attempts, no jitter) for new code.
func PlatformRetryPolicy() RetryPolicy {
	return RetryPolicy{
		MaxRetries: 8,
		BackoffMs: []int{
			30_000,      // 30s
			120_000,     // 2m
			600_000,     // 10m
			1_800_000,   // 30m
			7_200_000,   // 2h
			14_400_000,  // 4h
			28_800_000,  // 8h
			57_600_000,  // 16h
		},
		TimeoutSec: 10,
	}
}

// NextRetryDelay computes the delay before attempt n (0-indexed) with full
// jitter: uniform in [0, base]. Full jitter is the AWS-architecture
// recommended strategy for client-facing retries — it spreads redelivery
// across the whole window instead of synchronized bursts.
func (p RetryPolicy) NextRetryDelay(attempt int, rng *rand.Rand) time.Duration {
	if attempt < 0 {
		attempt = 0
	}
	if attempt >= len(p.BackoffMs) {
		attempt = len(p.BackoffMs) - 1
	}
	base := p.BackoffMs[attempt]
	if base <= 0 {
		return 0
	}
	if rng == nil {
		return time.Duration(base) * time.Millisecond
	}
	return time.Duration(rng.Int63n(int64(base))) * time.Millisecond
}

// ShouldAbandon reports whether a delivery with retryCount failures
// should be marked ABANDONED (moves to the dead-letter queue for manual
// review; merchants are notified after abandonment via the alert channel).
func (p RetryPolicy) ShouldAbandon(retryCount int) bool {
	maxRetries := p.MaxRetries
	if maxRetries <= 0 {
		maxRetries = 8
	}
	return retryCount >= maxRetries
}

// EndpointPolicy returns the endpoint's own policy, falling back to the
// platform default when the endpoint has not customised one — the
// "not codified" ambiguity is removed: there is always a resolved policy.
func EndpointPolicy(ep *WebhookEndpoint) RetryPolicy {
	if ep == nil {
		return PlatformRetryPolicy()
	}
	if ep.RetryPolicy.MaxRetries <= 0 || len(ep.RetryPolicy.BackoffMs) == 0 {
		return PlatformRetryPolicy()
	}
	if ep.RetryPolicy.TimeoutSec <= 0 {
		ep.RetryPolicy.TimeoutSec = 10
	}
	return ep.RetryPolicy
}

// RetryableStatus classifies HTTP outcomes: 5xx and 429 are retryable,
// 4xx (except 429) are permanent failures (bad signature/payload — retrying
// cannot help), network errors are retryable.
func RetryableStatus(statusCode int, transportErr error) bool {
	if transportErr != nil {
		return true
	}
	if statusCode == 429 {
		return true
	}
	if statusCode >= 500 {
		return true
	}
	return false
}
