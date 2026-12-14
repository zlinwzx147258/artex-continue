package llm

// F260 — "throttle, not fault" classification.
//
// R327 measured 95% of production breaker trips caused by rate limiting
// (`gateway_concurrency_limit` 69% + `status 429` 26%) while the same profile went
// on to serve requests successfully within 1–46s (median 7s) after 33/33 of them.
// The breaker needs to tell those apart from real provider faults, so this pins the
// classifier against the exact wordings production emitted, plus the traps that
// would silently widen it into "every failure is pacing".

import "testing"

func TestF260RateLimitedFailureClassifiesProductionWordings(t *testing.T) {
	pass := []string{
		// The literal production line (startup-b25.log, 1794 occurrences).
		`openai-responses: gateway_concurrency_limit: Concurrency limit exceeded for user, please retry later`,
		`openai-responses: gateway_concurrency_limit: Concurrency limit exceeded for account, please retry later`,
		`openai-responses: gateway_queue_full`,
		`openai-responses: status 429: {"error":{"message":"slow down"}}`,
		`anthropic: status 429: rate_limit_error`,
		`openai: 429 Too Many Requests`,
		`gw: status 429: upstream peer said status 404: model not found`,
	}
	for _, s := range pass {
		if !IsRateLimitedFailure(s) {
			t.Fatalf("must classify as throttling: %q", s)
		}
	}
	fail := []string{
		``,
		// Real faults: the provider is broken, so the breaker keeps its authority.
		`openai-responses: status 502: Upstream service temporarily unavailable`,
		`openai-responses: upstream_error: Upstream service temporarily unavailable`,
		`openai-responses: status 500: internal error`,
		`openai-responses: status 503: service unavailable`,
		`dial tcp 127.0.0.1:8787: connection reset by peer`,
		`unexpected EOF`,
		`context deadline exceeded`,
		// Traps: a 5xx whose BODY quotes a 429, and a 500 that mentions a limit.
		// The error's OWN status decides (the F211/R193 caliber), otherwise a dead
		// provider would be excused as pacing for as long as it keeps failing.
		`gw: status 502: upstream peer said status 429: slow down`,
		`gw: status 500: concurrency limit exceeded upstream`,
	}
	for _, s := range fail {
		if IsRateLimitedFailure(s) {
			t.Fatalf("must NOT be excused as throttling: %q", s)
		}
	}
}

// The classifier must agree with the layer that already owned the concurrency
// family (F204's IsConcurrencyLimited): one error, one verdict — the defect class
// R171/F211 kept having to fix.
func TestF260RateLimitedFailureAgreesWithConcurrencyLimited(t *testing.T) {
	for _, s := range []string{
		`openai-responses: gateway_concurrency_limit: Concurrency limit exceeded for user, please retry later`,
		`gateway: too many concurrent requests`,
	} {
		err := &staticErr{s}
		if IsConcurrencyLimited(err) && !IsRateLimitedFailure(s) {
			t.Fatalf("IsConcurrencyLimited says yes, IsRateLimitedFailure says no: %q", s)
		}
	}
}

type staticErr struct{ s string }

func (e *staticErr) Error() string { return e.s }
