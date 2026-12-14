package agent

import "testing"

// F198: the exact production 429 body R161 captured. Providers put a machine
// type tag on every 429 — `rate_limit_error` here says nothing about *why* — and
// the reason ("用量上限：请升级") is a used-up plan, which no retry clears.
//
// Before the fix this classified false: rate_limit_error matched the
// transient-rate-limit veto, so the exhausted account was treated as a
// resendable rate limit. No quota failover, no breaker, and the 6 compaction
// retries R161 measured all re-burned the same dead account (0 summaries).
func TestF198PlanCapExhaustedOutranksRateLimitTag(t *testing.T) {
	positive := []string{
		`anthropic: status 429: {"type":"rate_limit_error","message":"已达到 Token Plan 用量上限：请升级"}`,
		`status 429: {"error":{"type":"rate_limit_error","message":"Token Plan 用量上限"}}`,
		`{"message":"套餐用量已达上限，请升级套餐"}`,
		`{"error":{"type":"rate_limit_error","message":"usage allowance reached"}}`,
	}
	for _, m := range positive {
		if !IsQuotaExhaustedMessage(m) {
			t.Errorf("expected quota classification (plan cap) for %q", m)
		}
	}

	// The veto must keep working for genuine pacing limits, even when the body
	// carries a 429 type tag: those recover on their own and must stay on the
	// current provider instead of rotating the chain.
	negative := []string{
		`status 429: {"type":"rate_limit_error","message":"rate limit exceeded, retry after 20s"}`,
		`RESOURCE_EXHAUSTED: rate limit exceeded`,
		`quota exceeded for quota metric GenerateRequestsPerMinutePerProjectPerBaseModel`,
		`tokens per minute quota exceeded`,
		`status 429: {"type":"rate_limit_error","message":"too many requests per minute"}`,
	}
	for _, m := range negative {
		if IsQuotaExhaustedMessage(m) {
			t.Errorf("unexpected quota classification (transient rate limit) for %q", m)
		}
	}
}

// F198 hardening: a bare "用量已达上限" or "用量上限" must NOT count on its own —
// "每分钟用量已达上限" is a pacing limit that clears by waiting. Rotating the chain
// away from a merely rate-limited provider would waste a healthy account, which is
// the same class of mistake as the bug being fixed, mirrored.
func TestF198PacingWindowVetoesBareUsageCap(t *testing.T) {
	negative := []string{
		`status 429: {"type":"rate_limit_error","message":"每分钟用量已达上限，请稍后再试"}`,
		`status 429: 用量上限每分钟重置一次`,
		`status 429: {"message":"用量已达上限","retry_after":30} per minute`,
		`status 429: 套餐用量已达上限，每分钟恢复`,
	}
	for _, m := range negative {
		if IsQuotaExhaustedMessage(m) {
			t.Errorf("pacing limit misclassified as plan exhaustion for %q", m)
		}
	}

	// Without a pacing window the same wording IS a dead plan.
	positive := []string{
		`status 429: {"type":"rate_limit_error","message":"已达到 Token Plan 用量上限：请升级"}`,
		`{"message":"套餐用量已达上限，请升级套餐"}`,
	}
	for _, m := range positive {
		if !IsQuotaExhaustedMessage(m) {
			t.Errorf("plan exhaustion missed for %q", m)
		}
	}
}
