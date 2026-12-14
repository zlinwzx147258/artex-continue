package llm

import "strings"

// F192 · permanent (non-retryable) request errors.
//
// Background: a production compaction loop re-sent the SAME request bodies 321
// times against a MiniMax-M3.1-Flash profile, because the summarizer/compactor
// pin Thinking="disabled" and that model rejects it outright:
//
//	status 400: {"type":"error","error":{"type":"invalid_request_error",
//	  "message":"invalid params, model \"MiniMax-M3.1-Flash\" requires adaptive
//	  thinking; thinking.type=\"disabled\" (including reasoning.effort=none) is
//	  not allowed (2013)"}}
//
// The transport layer was already correct — isRetryableStatus excludes 400 — but
// every caller above it treated any non-overflow error as transient and retried:
// compaction.streamSummary (maxStreamingRetries) and the compactor's per-round
// block fold (cooldown 60s, forever). A malformed request is a fact about the
// request, not a transient condition: resending identical bytes cannot fix it.
//
// The classifier is deliberately narrow, because "400 means give up" would be
// wrong for one real family: an oversized-image / payload-too-large rejection is
// recoverable by shrinking the request, and the callers that do shrink need to
// see it as such. Those are matched first and excluded.

// isPermanentRequestError reports whether err describes a request the provider
// will keep rejecting unmodified, so no automatic retry can help.
func isPermanentRequestError(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	// F201 (R164 缺口④): 429 (rate limit) is NOT a fact about the request. It
	// describes a provider-side state that changes on its own: a rate window
	// refills. R164 measured a 429 carrying "is not allowed" being classified
	// permanent, which burned the whole retry budget (8 calls / 7s) and then locked
	// the block for 6h — exactly backwards, since the only correct action for a 429
	// is to back off and retry. Matched BEFORE the permanent markers so a body that
	// also happens to say "not allowed" cannot re-promote it.
	//
	// 403 is NOT handled by a blanket entry here (F202). F201 put the whole status
	// in this bypass on the theory that a 403 is "often a temporary ban or a WAF
	// block". That theory holds only for the transient wordings; production 403s
	// were all permanent (subscription expired / permission_error / "not
	// supported"), and exempting them re-sent one dead request 8 times per block
	// across 66 block-groups (startup-restore.log) without a single success. The
	// status is now split by BODY SEMANTICS in classifyForbidden below: transient
	// wording stays retryable, permanent wording is promoted, and a bare 403 with
	// no evidence keeps F201's conservative non-permanent verdict.
	if ClassifyForbidden(err) == ForbiddenTransient {
		return false
	}
	// F202: the mirror half — a 403 whose body states an auth/subscription fact is
	// permanent, and is decided HERE so the shrinkable/"image" block below cannot
	// quietly reinterpret a 403 that merely mentions a shrinkable word. A 403 with
	// no such wording falls through as non-permanent, keeping F201's verdict.
	if ClassifyForbidden(err) == ForbiddenPermanent {
		return true
	}
	// F382/R382 · an upstream CONTENT-SAFETY rejection is not a fact about these
	// bytes, and must not reach the status switch below.
	//
	// Production (startup-b32.log, exp=14) poisoned two whole compaction blocks for
	// the full TTL on this 400:
	//
	//	status 400: {"error":{"message":"上游返回 400: Inappropriate input/output
	//	  rejected for security reasons","type":"invalid_request_error"}}
	//
	// Every marker below is satisfied by that body — HTTPStatus 400 AND the literal
	// "invalid_request_error" — so F192's "resending identical bytes cannot help"
	// ruled it permanent, the compactor called poisonBlock, and the block was then
	// skipped as "previously failed permanently". The same wording also aborted the
	// task's PLANNER round twice in the same window (02:50:48, 03:01:03), i.e. this
	// was never a compaction-only or model-config problem: it is a moderation
	// verdict on the conversation CONTENT of a penetration-testing tool, where
	// payloads, IPs and reverse-engineering notes are the work product.
	//
	// The premise of the permanent arm is "identical request ⇒ identical verdict".
	// That premise is false for a moderation classifier: R382 re-sent the two
	// failing blocks' reconstructed inputs (real summaries, real system prompt)
	// against the same profile and got 200 on 4/4 attempts in the first wave and
	// 4/4 in a second, higher-fidelity wave. The verdict is NON-DETERMINISTIC, so
	// re-sending is exactly the right move and condemning the block is the wrong
	// one. This is the same shape as F201/F202's 403 tripwire: a status that can be
	// transient is split out before the status switch, never by status alone.
	//
	// NOT a blanket 400 bypass (unlike the 429/403 cases above): only the moderation
	// wordings are diverted, so a genuinely malformed request — unknown parameter,
	// bad schema, unsupported field — keeps F192's permanent verdict below.
	if ContentSafetyRejected(err) {
		return false
	}
	// F215/R200④: the transient status half is also this error's OWN status now.
	// The bare "status 429"/"status 408"/"status 5xx" substrings matched an upstream
	// status QUOTED in a 400's body ("... we earlier saw status 429 ..."), which
	// demoted a genuinely malformed request to retryable — the mirror image of the
	// permanent block's defect, and the reason both halves are read the same way.
	switch HTTPStatus(err) {
	case 429, 408, 500, 502, 503, 504:
		return false
	}
	for _, transient := range []string{
		"rate_limit", "rate limit", "too many requests",
		"temporarily banned", "temporary ban",
	} {
		if strings.Contains(s, transient) {
			return false
		}
	}
	// Recoverable-by-repair: the caller can shrink the payload, and some call
	// sites do exactly that. Never classify these as permanent.
	for _, shrinkable := range []string{
		"image",     // oversized/invalid image (imagebudget.go shrinks)
		"too large", // request/body too large
		"payload_too_large",
		"payload too large",
		"context length", "context_length", "too long", "maximum context",
	} {
		if strings.Contains(s, shrinkable) {
			return false
		}
	}
	// A too-small output cap is the caller's to raise — but ONLY when the message
	// says the cap exceeds a model limit. "unsupported_parameter: max_tokens"
	// (OpenAI reasoning models reject the key outright, see MaxTokensField) is the
	// opposite: no value of it works, so it stays permanent.
	if strings.Contains(s, "max_tokens") &&
		(strings.Contains(s, "maximum") || strings.Contains(s, ">") || strings.Contains(s, "exceed")) {
		return false
	}
	// F201 (R164 缺口③): a rejection phrased around the thinking/reasoning MODE is
	// permanent even when it arrives without a "status 400"/"invalid_request"
	// prefix. OpenAI's 200-with-error-body path surfaces it as "openai: <msg>",
	// and providers word it every way: "reasoning_effort is not supported",
	// "extended thinking is not available", gemini's "Thinking is not enabled".
	// Gated on the thinking/reasoning subject so a plain "model not available"
	// 5xx-style message cannot be promoted.
	if (strings.Contains(s, "thinking") || strings.Contains(s, "reasoning")) &&
		(strings.Contains(s, "not supported") || strings.Contains(s, "not available") ||
			strings.Contains(s, "not enabled") || strings.Contains(s, "unsupported")) {
		return true
	}
	// Definitely permanent: the request is malformed or the caller lacks access.
	// 401/404/422 are grouped with 400 for the same reason task_llm's
	// isRetryableStreamError already refuses to retry them. 403 is deliberately
	// NOT here any more (F201, R164 缺口④): see the transient block above.
	//
	// F215/R200④: the status half is decided by THIS error's own status through
	// HTTPStatus, not by the substring "status 400" sitting anywhere in the text.
	// The bare form had two defects the caliber does not:
	//   - no digit boundary: "status 40001" (a 4-digit gateway/business code, which
	//     several providers copy verbatim after the word "status") contains
	//     "status 400", so a non-4xx error was declared unretryable;
	//   - no position: a 400 whose body merely QUOTED an upstream "status 401" lost
	//     nothing here, but the mirror block below did — see the note there.
	// Wording stays a substring test: "invalid_request_error" and friends are
	// claims about the body's semantic content, and any occurrence is evidence.
	switch HTTPStatus(err) {
	case 400, 401, 404, 422:
		return true
	}
	for _, code := range []string{
		"invalid_request_error", "invalid_request", "unsupported_parameter",
		"not recognized", "requires adaptive thinking", "is not allowed",
	} {
		if strings.Contains(s, code) {
			return true
		}
	}
	return false
}

// IsPermanentRequestError is the exported form, for packages outside llm
// (compaction, agent) that own their own retry loops.
func IsPermanentRequestError(err error) bool { return isPermanentRequestError(err) }

// IsThinkingModeRejected reports whether the provider refused a request because
// of the thinking/reasoning mode ITSELF — e.g. MiniMax-M3.1-Flash:
//
//	invalid params, model "MiniMax-M3.1-Flash" requires adaptive thinking;
//	thinking.type="disabled" (including reasoning.effort=none) is not allowed (2013)
//
// This is the one permanent rejection that automatic recovery IS safe for,
// because the fix is to STOP asserting the mode rather than to resend the same
// bytes: a request that omits the field inherits the provider's own default,
// which for such a model is the mode it demands. Callers use it to retry exactly
// once with the override cleared (see agent.Compactor.compress and
// compaction.streamSummary).
//
// Deliberately narrower than IsPermanentRequestError: an unrelated 400 must not
// trigger a second call.
func IsThinkingModeRejected(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	// A rate-limited / temporarily banned response is never a statement about the
	// thinking mode, even when the body happens to mention it (R164 缺口④: a 429
	// carrying "is not allowed" triggered a second call). Clearing the mode cannot
	// fix a rate limit, so do not spend the fallback call on one.
	// F211/R193: a real 403 is decided by the same caliber as every other layer —
	// "is THIS error's status 403" — instead of the bare substring "status 403"
	// that used to sit in the list below. The substring matched the 403 wording
	// ANYWHERE in the text, so a genuine thinking-mode rejection whose body quoted
	// an upstream "status 403" silently lost its one fallback call. That is the same
	// defect R171 removed from ClassifyForbidden, back-filled here.
	//
	// Why one verdict for the whole status: no 403 can be a thinking-mode rejection.
	// Clearing thinking cannot fix a subscription, a permission, or a banned IP, and
	// a body that says "temporarily banned" says nothing about the mode either — so
	// all three ClassifyForbidden kinds answer false here. Routing through the
	// status caliber is what makes this layer agree with the classifier instead of
	// ruling on the same 403 twice with different evidence.
	if isForbiddenStatus(err) {
		return false
	}
	// F201: 5xx/408 are transport-retryable and say nothing about the thinking mode;
	// without this guard the wording fall-through below would treat "reasoning
	// backend is not available" (a 503) as a mode rejection and spend the one
	// fallback call on it.
	//
	// F215/R200④: same caliber as everywhere else — THIS error's own status. The
	// bare "status 429" substring matched "status 42901" (a 4-digit code), and such
	// a rejection silently lost the one "clear the mode and try once" call.
	switch HTTPStatus(err) {
	case 429, 408, 500, 502, 503, 504:
		return false
	}
	for _, transient := range []string{
		"rate_limit", "rate limit",
		"too many requests", "temporarily banned", "temporary ban",
	} {
		if strings.Contains(s, transient) {
			return false
		}
	}
	if !strings.Contains(s, "thinking") && !strings.Contains(s, "reasoning") {
		return false
	}
	for _, marker := range []string{
		"requires adaptive thinking", "adaptive thinking",
		"thinking.type", "reasoning.effort", "is not allowed",
		// F201 (R164 缺口③): the same rejection, worded differently. Each entry
		// requires the thinking/reasoning subject check above, so "model is not
		// supported" or "temperature is not supported" cannot match.
		"reasoning_effort",          // "reasoning_effort is not supported"
		"extended thinking",         // "extended thinking is not available"
		"thinking is not enabled",   // gemini: "Thinking is not enabled"
		"reasoning is not enabled",  //
		"thinking is not supported", //
	} {
		if strings.Contains(s, marker) {
			return true
		}
	}
	// Fall-through: any thinking/reasoning subject combined with an explicit
	// unusability word is the same class of rejection ("thinking ... not
	// available", "reasoning unsupported").
	return strings.Contains(s, "not supported") || strings.Contains(s, "not available") ||
		strings.Contains(s, "not enabled") || strings.Contains(s, "unsupported")
}

// IsConcurrencyLimited reports whether the upstream refused the request because a
// GATEWAY-SIDE concurrency window is full — the F204/R170 shape:
//
//	openai-responses: gateway_concurrency_limit: Concurrency limit exceeded for
//	user, please retry later
//
// This is a transient, self-clearing condition (the body itself says "retry
// later"): it is not a fact about the request, so it must never be promoted to a
// permanent error, and it is not quota exhaustion either — rotating the chain
// away from a merely-busy provider would burn a healthy profile.
//
// It needs its own predicate because the generic transient wording does not
// distinguish it from a transport blip: a connection reset clears in
// milliseconds, whereas a concurrency window clears on the order of seconds.
// Retrying both on the same schedule is what R170 measured — 145 hits at
// 20/second against a provider that had just asked for a pause. Callers use this
// to back off on a slower, jittered schedule (server.taskLLMRetryBackoff).
func IsConcurrencyLimited(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	// A 429/403/5xx is a different layer with its own handling, so this predicate
	// reads WORDING ONLY — it does not look at the error's status. That asymmetry
	// with IsRateLimitedFailure is deliberate and unchanged: the breaker must let a
	// 429 through as pacing while a 502 stays a fault, but the backoff ladder cares
	// only about "is this a full concurrency window".
	//
	// F269/R333: the wording no longer lives here as a private copy. It is the
	// declared concurrency SUBSET of rateLimitMarkers (retry_gate.go), so the two
	// predicates cannot drift apart the way they did when this list alone carried
	// "concurrency exceeded" and the other did not.
	return isConcurrencyWording(s)
}

// concurrencyLimitMarkers is the SUBSET of retry_gate.go's rateLimitMarkers that
// names CONCURRENCY itself.
//
// It is deliberately narrower than the full table, and that is a contract, not an
// oversight: IsConcurrencyLimited selects F204's slow jittered backoff ladder
// (1.5s→30s) for a full concurrency WINDOW, which clears in seconds. Widening this
// list to the rate/throttle wordings ("rate limit", "too many requests",
// "gateway_queue_full") would push a bare 429 onto that ladder even with F260 pacing
// OFF — precisely the "byte-for-byte old behaviour" that task_llm.go's rollback path
// promises and that TestF260PacingWidensTheBackoffLadder pins ("pacing off: a plain
// 429 must keep the configured interval").
//
// F269 therefore unifies the WORDING TABLE without widening this predicate. The
// invariant is one-directional:
//
//	IsConcurrencyLimited(x) == true  ⟹  IsRateLimitedFailure(x) == true
//
// which is the direction that matters — anything the narrow predicate calls a
// throttle can never be counted as a fault by the wide one — while the converse is
// explicitly allowed to be false. TestF269ConcurrencyMarkersAreASubsetOfRateLimit-
// Markers asserts the containment, so an edit to one list alone fails there.
var concurrencyLimitMarkers = []string{
	"gateway_concurrency_limit",
	"concurrency_limit", "concurrency limit",
	"too many concurrent", "max concurrency",
	"concurrent request limit", "concurrency exceeded",
}
