package llm

// F269/R333 — the two throttle predicates must share ONE wording table.
//
// R333 measured the defect directly:
//
//	"gateway: concurrency exceeded"
//	  → IsRateLimitedFailure = false   (its private list lacked "concurrency exceeded")
//	  → IsConcurrencyLimited  = true   (its private list had it)
//
// One error, two verdicts — and the two verdicts drive OPPOSITE actions. The first
// decides "this is a fault, stop dialing this provider" (the breaker); the second
// decides "this is a throttle, back off and re-dial the SAME provider" (F204's
// ladder). An error that both layers see therefore must not be a fault in one and a
// throttle in the other, which is the exact split F260 was written to close.
//
// The fix keeps two predicates (their semantics ARE different — see the status-code
// note below) but gives them one table: rateLimitMarkers, with
// concurrencyLimitMarkers as a declared subset. These tests pin the table, the
// subset containment, and the one-directional agreement that makes the drift
// impossible to reintroduce silently.

import "testing"

// The literal R333 reproducer: MUST be a throttle for BOTH predicates.
//
// This is the red case. Before F269 the wide predicate returned false here.
func TestF269ConcurrencyExceededAgreesAcrossBothPredicates(t *testing.T) {
	const s = "gateway: concurrency exceeded"
	if !IsConcurrencyLimited(&staticErr{s}) {
		t.Fatalf("IsConcurrencyLimited must say yes: %q", s)
	}
	if !IsRateLimitedFailure(s) {
		t.Fatalf("IsRateLimitedFailure must say yes for %q — R333: it said no while "+
			"IsConcurrencyLimited said yes, so the same error was backed off by one "+
			"layer and tripped as a fault by the other", s)
	}
}

// One error, one verdict: every wording the narrow predicate accepts MUST also be
// accepted by the wide one. This is the direction that matters, because only the
// wide predicate can excuse a failure from the breaker — a throttle the narrow one
// honours but the wide one rejects is a provider cooled down for asking us to slow
// down, which is the F260 false-trip class.
//
// The CONVERSE is deliberately NOT asserted: see
// TestF269ConcurrencyPredicateStaysNarrowBelow.
func TestF269EveryConcurrencyWordingIsAlsoARateLimit(t *testing.T) {
	wordings := []string{
		`gateway: concurrency exceeded`,
		`openai-responses: gateway_concurrency_limit: Concurrency limit exceeded for user, please retry later`,
		`gateway_concurrency_limit`,
		`concurrency_limit`,
		`concurrency limit reached`,
		`gateway: too many concurrent requests`,
		`max concurrency reached`,
		`concurrent request limit reached`,
		// No status of its own is required for the implication, but a 429 carrying
		// concurrency wording is the most common production shape.
		`anthropic: status 429: concurrency limit exceeded`,
	}
	for _, s := range wordings {
		narrow := IsConcurrencyLimited(&staticErr{s})
		wide := IsRateLimitedFailure(s)
		if narrow && !wide {
			t.Fatalf("narrow=yes wide=no for %q — the unified table is not unified", s)
		}
		if !narrow {
			t.Fatalf("IsConcurrencyLimited must accept %q", s)
		}
	}
}

// The table itself, as a containment fact rather than a sample: every marker the
// narrow predicate consults must appear in the wide table too. A future edit that
// adds a concurrency marker to only one list fails HERE, at the table, instead of
// surfacing as a mis-classified production error months later.
func TestF269ConcurrencyMarkersAreASubsetOfRateLimitMarkers(t *testing.T) {
	inWide := make(map[string]bool, len(rateLimitMarkers))
	for _, m := range rateLimitMarkers {
		inWide[m] = true
	}
	for _, m := range concurrencyLimitMarkers {
		if !inWide[m] {
			t.Fatalf("concurrencyLimitMarkers contains %q, which rateLimitMarkers does not: "+
				"the narrow predicate would accept a wording the wide one rejects", m)
		}
	}
}

// The narrow predicate must NOT be widened into "any throttle". F204's ladder
// (1.5s → 30s, jittered) is for a full concurrency WINDOW, which clears in seconds;
// a bare 429 has its own configured interval, and with F260 pacing OFF that
// behaviour is promised byte-for-byte (task_llm.go's rollback path, pinned by
// TestF260PacingWidensTheBackoffLadder: "pacing off: a plain 429 must keep the
// configured interval").
//
// F269 unifies the WORDING, not the semantics. This test states the asymmetry out
// loud so a future "unify them completely" change has to argue with it first.
func TestF269ConcurrencyPredicateStaysNarrowBelow(t *testing.T) {
	rateOnly := []string{
		`anthropic: status 429: rate_limit_error`,
		`openai: 429 Too Many Requests`,
		`openai-responses: gateway_queue_full`,
	}
	for _, s := range rateOnly {
		if IsConcurrencyLimited(&staticErr{s}) {
			t.Fatalf("IsConcurrencyLimited must NOT match %q: it would push a plain "+
				"throttle onto F204's concurrency ladder even with pacing off", s)
		}
		if !IsRateLimitedFailure(s) {
			t.Fatalf("IsRateLimitedFailure must match %q", s)
		}
	}
}

// F260's own design must survive the unification untouched: the error's OWN status
// still decides, so a 5xx whose body merely QUOTES a 429 or mentions a limit stays a
// FAULT. Widening the wording table must not have widened this.
func TestF269StatusStillDecidesBeforeWording(t *testing.T) {
	faults := []string{
		`gw: status 502: upstream peer said status 429: slow down`,
		`gw: status 500: concurrency limit exceeded upstream`,
		`gw: status 503: concurrency exceeded`,
	}
	for _, s := range faults {
		if IsRateLimitedFailure(s) {
			t.Fatalf("a 5xx that merely quotes a throttle must stay a fault: %q", s)
		}
	}
	// And the throttle status itself still wins over any wording.
	if !IsRateLimitedFailure(`gw: status 429: whatever the body says`) {
		t.Fatal("status 429 must be pacing regardless of wording")
	}
}

// IsConcurrencyLimited must not look at status at all — that is its documented
// asymmetry (the breaker layer owns status codes). Stated as a test because the
// unification could tempt someone to add the 429 check "for symmetry", which would
// silently move every bare 429 onto the concurrency ladder.
func TestF269ConcurrencyPredicateIgnoresStatus(t *testing.T) {
	// A 502 carrying concurrency WORDING is still a concurrency signal to the
	// backoff layer: it says nothing about the breaker, which reads statuses.
	if !IsConcurrencyLimited(&staticErr{`gw: status 502: concurrency limit`}) {
		t.Fatal("IsConcurrencyLimited reads wording only; status is the breaker's job")
	}
	if IsRateLimitedFailure(`gw: status 502: concurrency limit`) {
		t.Fatal("the wide predicate must let that 502 through as a fault (F260 design)")
	}
	if IsConcurrencyLimited(nil) {
		t.Fatal("a nil error is never a concurrency limit")
	}
}
