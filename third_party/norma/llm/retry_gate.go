package llm

// F251 · a retry gate carried on the request context.
//
// R310 established that the establishment-retry loop in retry.go can burn a whole
// outage budget on a provider that every other caller in the process has already
// proven dead: production measured 21 attempts × ~20.4s ≈ 428s for ONE logical
// request against an endpoint returning 502 for minutes.
//
// The decision "is this provider still worth dialing" belongs to the layer that OWNS
// the circuit-breaker state (the host's llmpool.Registry), not to this package: this
// package has no breaker, no policy, and no knowledge of the other profiles a
// failover could use. So the host installs a callback on the context and the loop
// reports each failed attempt to it.
//
// The callback both COUNTS and DECIDES — it is not a read-only predicate, and that
// distinction is load-bearing. With a read-only predicate the breaker could only
// learn one failure per fully exhausted ladder, so "3 consecutive failures" would
// still have meant 3 × 428s ≈ 21 minutes. Reporting per attempt makes the threshold
// mean what R310 asked for: 3 × 502 stops the ladder.
//
// Contract, kept deliberately tiny:
//
//   - no gate on the context → retry exactly as before (every existing caller and
//     test is untouched);
//   - gate returns true   → this attempt failed, and another one may run;
//   - gate returns false  → stop retrying NOW and surface the failure just observed;
//     the caller's own failover layer then does its job.
//
// The gate is consulted only for the RETRY decision, never before the first attempt:
// a closed→open transition must still be observable by the attempt that proves it,
// and a half-open probe (the breaker's window having expired) is precisely the case
// where the first attempt must run.

import (
	"context"
	"strings"
)

// F260 · is this failure a THROTTLE rather than a fault?
//
// R327 measured 61 production trips and found 69% of them triggered by
// `gateway_concurrency_limit` and 26% by `status 429` — i.e. 95% of the breaker's
// production work was spent on rate limiting. The decisive evidence was the other
// side of the window: after 33/33 trip events the very same profile served a
// request successfully within 1–46 seconds (median 7s). A one-minute cooling
// window therefore outlived the condition it reacted to by an order of magnitude,
// which makes those trips false positives in the strict sense — the provider was
// never unavailable.
//
// The two causes need opposite handling, and that is what this predicate exists
// for. A throttle is a statement about the CALLER'S RATE ("you are asking too
// fast, retry later"), so the correct answer is to wait seconds and re-dial the
// SAME provider. A 5xx is a statement about the PROVIDER (it is broken), so the
// correct answer is to stop dialing it. Treating the first like the second is what
// R327 caught: the breaker rerouted work off a healthy provider and, worse, the
// reroute hid the throttling from the pacing ladder that F204 built for it.
//
// Deliberately narrow: only a status that NAMES a limit, or a wording that names
// one. A bare timeout, a reset, an EOF, or any 5xx is NOT a throttle, so the
// breaker keeps all of its authority over real faults.
//
// The wording half of that decision lives in rateLimitMarkers below (F269), which
// IsRateLimitedFailure shares with IsConcurrencyLimited.
func IsRateLimitedFailure(failure string) bool {
	s := strings.ToLower(failure)
	if s == "" {
		return false
	}
	// If the error carries its OWN status, that status decides — the same caliber
	// F211/R193 established (status403Re reads the FIRST "status <code>" with a
	// word boundary). This is what stops a 502 whose body merely QUOTES a 429 body,
	// or a 500 that mentions a "concurrency limit", from being excused as pacing:
	// the provider failed, and the breaker must see it.
	if m := status403Re.FindStringSubmatch(s); m != nil {
		return m[1] == "429"
	}
	// No status of its own → the gateway's pacing verdicts, read from the ONE table
	// (rateLimitMarkers). Production wording (startup-b25.log):
	//   gateway_concurrency_limit: Concurrency limit exceeded for user, please retry later
	//   gateway_queue_full
	// Both mean "the gateway is at capacity for you right now", both self-clear in
	// seconds, and both say so in the body.
	return isRateLimitWording(s)
}

// rateLimitMarkers is THE wording table for throttling — the single source of
// truth F269/R333 asked for. Both predicates read it, so the two can no longer
// disagree about what a throttle is.
//
// R333 measured the defect this replaces: `gateway: concurrency exceeded` was
// classified `IsConcurrencyLimited == true` but `IsRateLimitedFailure == false`,
// because only the second table carried "concurrency exceeded". One error, two
// verdicts — and the pair is load-bearing: IsRateLimitedFailure decides "this is a
// fault, stop dialing this provider" (the breaker), while IsConcurrencyLimited
// decides "this is a throttle, back off and re-dial the SAME provider" (F204's
// ladder). An error both layers see must not be a fault in one and a throttle in
// the other; that is exactly the split F260 exists to close.
//
// The list is grouped by family: every CONCURRENCY wording first, then the
// throttle wordings that are not about concurrency. concurrencyLimitMarkers below
// is the remainder of that first group, declared rather than re-typed, and
// f269_ratelimit_test.go asserts the containment so the two cannot drift apart
// again.
var rateLimitMarkers = []string{
	// --- concurrency family: a per-caller window or queue is full ---
	"gateway_concurrency_limit",
	"concurrency_limit", "concurrency limit",
	"too many concurrent", "max concurrency",
	"concurrent request limit", "concurrency exceeded",
	// --- throttle wordings that are NOT concurrency: rate/quota pacing ---
	"gateway_queue_full",
	"rate_limit", "rate limit", "too many requests",
}

// concurrencyLimitMarkers (in permanent.go) is the declared SUBSET of
// rateLimitMarkers naming CONCURRENCY itself — see its own comment there for why it
// is deliberately narrower than this table.

// isRateLimitWording reports whether s names a throttle, using the full table.
func isRateLimitWording(s string) bool {
	for _, marker := range rateLimitMarkers {
		if strings.Contains(s, marker) {
			return true
		}
	}
	return false
}

// isConcurrencyWording reports whether s names a concurrency window, using the
// declared subset.
func isConcurrencyWording(s string) bool {
	for _, marker := range concurrencyLimitMarkers {
		if strings.Contains(s, marker) {
			return true
		}
	}
	return false
}

// retryGateKey is the context key for the failed-attempt callback. A private struct
// type keeps it collision-free across packages.
type retryGateKey struct{}

// RetryGate is invoked after each FAILED, retryable attempt with a short
// human-readable description of that failure. Returning false stops the loop.
//
// It runs on the failure path of every attempt, so it must be cheap and safe for
// concurrent use.
type RetryGate func(failure string) bool

// WithRetryGate returns a context whose establishment-retry loop reports failed
// attempts to gate. A nil gate is a no-op.
func WithRetryGate(ctx context.Context, gate RetryGate) context.Context {
	if ctx == nil || gate == nil {
		return ctx
	}
	return context.WithValue(ctx, retryGateKey{}, gate)
}

// retryAllowed reports whether the loop may re-attempt after this failure. No gate →
// true, which is the historical behaviour byte for byte.
func retryAllowed(ctx context.Context, failure string) bool {
	if ctx == nil {
		return true
	}
	gate, ok := ctx.Value(retryGateKey{}).(RetryGate)
	if !ok || gate == nil {
		return true
	}
	return gate(failure)
}
