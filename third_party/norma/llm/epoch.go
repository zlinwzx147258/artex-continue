package llm

// FailoverEpoch is an OPTIONAL interface a Provider may implement to report the
// identity of the configuration it currently points at (profile id, binding,
// global source).
//
// Why this exists (F201, R164 缺口⑤): a permanent-failure record ("poison") is a
// statement about ONE upstream's behaviour. Whoever records it must stop
// honouring it the moment the request would go somewhere else, because a
// different model/profile is a genuinely different request — the reason the
// failure existed may not apply. R164 measured the opposite: after switching a
// task to a working fake upstream, the compactor still made 0 calls for the full
// 6h TTL, so the ALERT that tells an operator to "check thinking_type /
// reasoning_effort" did not take effect when they actually did.
//
// The interface is optional on purpose: a plain provider (a test double, a
// hand-built adapter) has no notion of failover, and "" from FailoverEpochOf
// means "unknown, keep the TTL-only behaviour".
type FailoverEpoch interface {
	// FailoverEpoch returns a stable string for the currently-resolved upstream.
	// It MUST change when the resolved source changes (profile switch, failover,
	// rebinding) and MUST NOT change between calls that resolve the same source.
	// "" means "cannot tell", which disables epoch-based invalidation.
	FailoverEpoch() string
}

// FailoverEpochOf reports p's failover epoch, or "" when p does not expose one.
// Callers treat "" as "unknown" and must not invalidate anything on it.
func FailoverEpochOf(p Provider) string {
	if p == nil {
		return ""
	}
	e, ok := p.(FailoverEpoch)
	if !ok {
		return ""
	}
	return e.FailoverEpoch()
}