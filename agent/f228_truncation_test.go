package agent

// F228 · the compactor's output cap (regression: task 12 compaction starvation).
//
// THE DEFECT. Every §4 body call carried a hard-coded `MaxTokens: 1500`. That
// number is OUR cap, not the provider's — it travelled on the wire
// (`raw_request = {..., "max_output_tokens": 1500}`). Measured against real work it
// is far too small: on the healthy profile 222 (5 days, status='ok') compactor
// output was p50=1500, p90=5529, p99=12876, max=20743 (n=2542). A p50 EXACTLY at
// the cap is the tell; F232/R246 corrected the share to 968/2692 = 36.0% (not
// "more than half" — a p50 at the cap only bounds it from below).
//
// WHY IT STARVED ONE PROFILE AND NOT ANOTHER (this is what made it look like a
// provider bug): profile 222 overshoots the cap and still returns text plus
// incomplete_details, so it kept producing digests. Profile 4 (MiniMax-M3.1-Flash)
// honours the cap strictly, spends the budget on thinking, and returns
// stop_reason=max_tokens with NO visible text — which compressWith could only
// report as "empty body from model". That error is neither permanent nor
// deadline-related, so foldBlock retried the same block forever and no digest was
// ever written. Production's five lines at 02:56:36 / 02:56:50 / 03:08:41 /
// 03:08:52 / 03:08:55 are that mechanism, each with output_tokens == 1500 exactly.
//
// These tests pin the four behaviours the fix must have, plus the two knobs it
// must not break.

import (
	"context"
	"errors"
	"iter"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// truncatingProvider emulates the MiniMax shape: it always spends exactly the
// requested budget, reports stop_reason=max_tokens, and returns NO visible text.
// This is the sandbox's stand-in for the production failure — deterministic, so the
// test asserts the mechanism rather than a provider's mood.
type truncatingProvider struct {
	mu    sync.Mutex
	calls []llm.CompletionRequest
	// succeedAt makes the Nth call return real text (0 = never). Used to prove the
	// escalation lands on a body rather than looping.
	succeedAt int
	// emptyButComplete emulates a GENUINELY empty answer: end_turn with few tokens.
	emptyButComplete bool
	// textAtCap returns a non-empty body while still being cut off, which is the
	// "silently truncated digest" shape.
	textAtCap bool
	// atCapComplete (F232/R246) is the FALSE-POSITIVE shape: a COMPLETE, valid
	// summary whose length happens to consume the entire budget, with stop_reason
	// end_turn — i.e. the model finished on its own. Arithmetically identical to
	// textAtCap (outTok == maxOut), distinguishable only by stop_reason.
	atCapComplete bool
	// growingText (F238/R258) is the shape that PROVES escalation is worth paying: a
	// body cut off at the cap whose LENGTH GROWS with the budget, i.e. the cap really
	// IS the binding constraint. textAtCap returns a FIXED-length body, which after
	// F238 correctly stops the ladder on the second rung (a bigger budget bought no
	// more text) — so the "escalation still climbs to the ceiling" contract has to be
	// pinned with this flag instead of with a constant-length body.
	growingText bool
}

func (p *truncatingProvider) n() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

func (p *truncatingProvider) maxOuts() []int {
	p.mu.Lock()
	defer p.mu.Unlock()
	out := make([]int, 0, len(p.calls))
	for _, c := range p.calls {
		out = append(out, c.MaxTokens)
	}
	return out
}

func (p *truncatingProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.mu.Lock()
	p.calls = append(p.calls, req)
	n := len(p.calls)
	p.mu.Unlock()

	if p.emptyButComplete {
		// A real empty answer: the model finished on its own, having produced almost
		// nothing. NOT truncation — raising the budget must not be the response.
		return llm.Message{Role: llm.RoleAssistant}, "end_turn", llm.Usage{OutputTokens: 3}, nil
	}
	if p.succeedAt > 0 && n >= p.succeedAt {
		return llm.Message{Role: llm.RoleAssistant,
				Content: []llm.ContentBlock{llm.TextBlock("这一片探索的结论（#1,#2）")}}, "end_turn",
			llm.Usage{OutputTokens: req.MaxTokens / 2}, nil
	}
	if p.atCapComplete {
		// F232/R246 RED case: a complete answer that used the whole cap and finished.
		// Same token arithmetic as textAtCap, but end_turn — this must NOT escalate.
		return llm.Message{Role: llm.RoleAssistant,
				Content: []llm.ContentBlock{llm.TextBlock("完整结论：这一片探索已经收敛（#1,#2）")}}, "end_turn",
			llm.Usage{OutputTokens: req.MaxTokens}, nil
	}
	if p.growingText {
		// F238/R258 green: the cap IS binding, so a bigger budget genuinely buys more
		// text and the ladder must keep climbing. Body length grows with the budget.
		body := strings.Repeat("字", req.MaxTokens/64)
		return llm.Message{Role: llm.RoleAssistant,
				Content: []llm.ContentBlock{llm.TextBlock(body)}}, "max_tokens",
			llm.Usage{OutputTokens: req.MaxTokens}, nil
	}
	if p.textAtCap {
		// Truncated but non-empty: the dangerous silent case.
		return llm.Message{Role: llm.RoleAssistant,
				Content: []llm.ContentBlock{llm.TextBlock("半句结论，没有写完")}}, "max_tokens",
			llm.Usage{OutputTokens: req.MaxTokens}, nil
	}
	// The production shape: budget fully consumed, nothing visible, stop=max_tokens.
	return llm.Message{Role: llm.RoleAssistant}, "max_tokens",
		llm.Usage{OutputTokens: req.MaxTokens}, nil
}

func (p *truncatingProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		msg, sr, u, err := p.Complete(ctx, req)
		if err != nil {
			yield(llm.StreamEvent{}, err)
			return
		}
		if txt := msg.Text(); txt != "" {
			if !yield(llm.StreamEvent{Type: llm.SETextDelta, Text: txt}, nil) {
				return
			}
		}
		if !yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: sr, Usage: u}, nil) {
			return
		}
	}
}

// newTruncationCompactor builds a Compactor with a pinned output budget. It does not
// touch the DB: compress() only needs prov + maxOut, so this keeps the red/green
// evidence independent of ARTEX_PG_DSN (R240 flagged SKIP-as-green as a coverage
// illusion — this test cannot skip).
func newTruncationCompactor(prov llm.Provider, maxOut int) *Compactor {
	c := NewCompactor(prov, "test-model")
	c.maxOut = maxOut
	return c
}

// buildTestInput is a small stand-in for buildCompressionInput; compress() takes the
// input string, so the block/graph machinery is not needed to test truncation.
func truncTestInput() string { return "成员：#1 intent, #2 fact" }

// RED: before the fix the compactor asked for 1500 tokens and, on a profile that
// honours the cap (MiniMax), got an empty body every time → zero digests.
// GREEN: the default request budget is now large, and a body that still gets cut
// off escalates instead of being reported as "empty body from model".
func TestF228DefaultOutputBudgetIsNot1500(t *testing.T) {
	got := compactMaxOut()
	if got == 1500 {
		t.Fatalf("compactor output budget is still 1500 — the starvation defect is back: %d", got)
	}
	if got < 4096 {
		t.Fatalf("compactor output budget %d is below p50 of real bodies (1500) by too little to matter", got)
	}
	if got > compactMaxOutCeil {
		t.Fatalf("default %d exceeds the ceiling %d", got, compactMaxOutCeil)
	}
}

// RED: "empty body from model" was the only error, so foldBlock classified it as
// transient and re-sent the identical request at the identical size forever.
// GREEN: truncation is its OWN error type, escalated within a bounded ladder.
//
// F238/R258 note: this used to drive the ladder with succeedAt=3 and a provider whose
// body NEVER GREW (every rung returned ""), and asserted all three rungs were paid.
// That is precisely the budget-swallowing shape R258 identified as the defect, so the
// escalation-is-worth-paying contract is now pinned by a provider whose text DOES grow
// (growingText), and the swallowing shape is pinned by TestF238SwallowedBudget*.
func TestF228TruncatedBodyEscalatesInsteadOfEmptyBody(t *testing.T) {
	prov := &truncatingProvider{growingText: true, succeedAt: 3} // fails at the first two budgets
	c := newTruncationCompactor(prov, 8192)
	ctx := context.Background()

	// compress() owns the ladder; compressAt is a single rung.
	body, err := c.compress(ctx, newColdGraph(nil, nil), block{Members: []int64{1, 2}}, nil)
	if err != nil {
		t.Fatalf("compress must escalate and eventually return a body, got %v", err)
	}
	if body == "" {
		t.Fatal("escalated compress returned an empty body")
	}
	outs := prov.maxOuts()
	want := []int{8192, 16384, 32768}
	if len(outs) != len(want) {
		t.Fatalf("call count = %d, want %d (one per ladder rung); budgets=%v", len(outs), len(want), outs)
	}
	for i := range want {
		if outs[i] != want[i] {
			t.Fatalf("budget ladder = %v, want %v", outs, want)
		}
	}
}

// The ladder MUST stop. An unbounded escalation is the F192 retry storm wearing a
// different hat.
//
// F238/R258: bounded is asserted with text that DOES grow (the only shape where
// paying more rungs is justified). The swallowing shape stops even earlier — it now
// costs ONE call, see TestF238SwallowedBudgetStopsAfterOneCall — which is the point
// of the F238 fix, not a weakening of this bound.
func TestF228EscalationIsBounded(t *testing.T) {
	prov := &truncatingProvider{growingText: true} // never succeeds, but text keeps growing
	c := newTruncationCompactor(prov, 8192)
	ctx := context.Background()

	_, err := c.compress(ctx, newColdGraph(nil, nil), block{Members: []int64{1, 2}}, nil)
	if err == nil {
		t.Fatal("a block that truncates at every rung must fail, not return a body")
	}
	var trunc *truncatedOutputError
	if !errors.As(err, &trunc) {
		t.Fatalf("err = %v, want a *truncatedOutputError so foldBlock leaves the block cold", err)
	}
	outs := prov.maxOuts()
	// 8192 → 16384 → 32768, and NOT a fourth call beyond the ceiling.
	if len(outs) != 3 {
		t.Fatalf("call count = %d, want 3 (bounded ladder); budgets=%v", len(outs), outs)
	}
	for _, o := range outs {
		if o > compactMaxOutCeil {
			t.Fatalf("ladder asked for %d, above the ceiling %d", o, compactMaxOutCeil)
		}
	}
}

// GREEN must not change the healthy path: a body that fits is returned on the first
// call, with no escalation and no extra request.
func TestF228HealthyBodyIsUnchanged(t *testing.T) {
	prov := &truncatingProvider{succeedAt: 1}
	c := newTruncationCompactor(prov, 8192)

	body, err := c.compress(context.Background(), newColdGraph(nil, nil), block{Members: []int64{1, 2}}, nil)
	if err != nil {
		t.Fatalf("healthy compress failed: %v", err)
	}
	if body == "" {
		t.Fatal("healthy compress returned an empty body")
	}
	if got := prov.n(); got != 1 {
		t.Fatalf("healthy path made %d calls, want exactly 1 (no escalation)", got)
	}
	if outs := prov.maxOuts(); len(outs) != 1 || outs[0] != 8192 {
		t.Fatalf("first call budget = %v, want [8192]", outs)
	}
}

// A GENUINELY empty answer (end_turn, 3 output tokens) is not truncation. Inflating
// the budget would not change it, and doing so burns calls.
func TestF228GenuinelyEmptyBodyIsNotTreatedAsTruncation(t *testing.T) {
	prov := &truncatingProvider{emptyButComplete: true}
	c := newTruncationCompactor(prov, 8192)

	_, err := c.compress(context.Background(), newColdGraph(nil, nil), block{Members: []int64{1, 2}}, nil)
	if err == nil {
		t.Fatal("an empty answer must still be an error")
	}
	var trunc *truncatedOutputError
	if errors.As(err, &trunc) {
		t.Fatalf("an end_turn empty body was misread as truncation: %v", err)
	}
	if !strings.Contains(err.Error(), "empty body from model") {
		t.Fatalf("err = %v, want the original empty-body wording", err)
	}
	if got := prov.n(); got != 1 {
		t.Fatalf("a genuinely empty body made %d calls, want 1 (no escalation)", got)
	}
}

// A body cut off at the cap but NON-empty is the silent-corruption case: folding it
// would store a half sentence as a digest the planner trusts. It must escalate too.
func TestF228TruncatedNonEmptyBodyIsRejected(t *testing.T) {
	prov := &truncatingProvider{textAtCap: true, succeedAt: 2}
	c := newTruncationCompactor(prov, 8192)

	body, err := c.compress(context.Background(), newColdGraph(nil, nil), block{Members: []int64{1, 2}}, nil)
	if err != nil {
		t.Fatalf("compress must escalate past the truncated body, got %v", err)
	}
	if strings.Contains(body, "半句") {
		t.Fatalf("the truncated (half-sentence) body was returned as a digest: %q", body)
	}
}

// F232/R246 — THE FALSE POSITIVE. A response that legitimately used its whole
// budget and finished normally (end_turn) must be accepted as the complete answer
// it is. RED before the fix: it was discarded, escalated 8192→16384→32768, and
// reported as truncation — and because handleCompressError leaves such a block COLD
// (never poisoned), the same block was re-selected every round and re-paid all
// three calls, never committing a digest. That is the F192 retry-storm shape,
// merely bounded to 3 calls per round.
func TestF232AtCapCompleteBodyIsNotTruncation(t *testing.T) {
	prov := &truncatingProvider{atCapComplete: true}
	c := newTruncationCompactor(prov, 8192)

	body, err := c.compress(context.Background(), newColdGraph(nil, nil), block{Members: []int64{1, 2}}, nil)
	if err != nil {
		t.Fatalf("a complete at-cap body (end_turn) must not be reported as truncation: %v", err)
	}
	if body == "" {
		t.Fatal("the complete body was dropped")
	}
	// THE REGRESSION ITSELF: exactly one call, at the original budget.
	if got := prov.n(); got != 1 {
		t.Fatalf("at-cap complete body made %d calls, want exactly 1 (no escalation); budgets=%v",
			got, prov.maxOuts())
	}
	if outs := prov.maxOuts(); len(outs) != 1 || outs[0] != 8192 {
		t.Fatalf("budgets = %v, want [8192] (must not climb the ladder)", outs)
	}
}

// The false positive must not become a false NEGATIVE: a body the provider SAYS is
// cut off is still rejected and escalated, even when it is non-empty.
func TestF232ReportedTruncationStillEscalates(t *testing.T) {
	prov := &truncatingProvider{textAtCap: true, succeedAt: 2}
	c := newTruncationCompactor(prov, 8192)

	body, err := c.compress(context.Background(), newColdGraph(nil, nil), block{Members: []int64{1, 2}}, nil)
	if err != nil {
		t.Fatalf("compress must escalate past the reported truncation, got %v", err)
	}
	if strings.Contains(body, "半句") {
		t.Fatalf("the half-sentence body was returned as a digest: %q", body)
	}
	if got := prov.n(); got != 2 {
		t.Fatalf("calls = %d, want 2 (escalated once, then succeeded); budgets=%v", got, prov.maxOuts())
	}
}

// The empty-body arithmetic signal must SURVIVE the fix: an empty body that burned
// the whole cap really was cut off mid-thinking (the MiniMax production shape).
//
// F238/R258: this used to demand the full three-rung ladder for exactly this shape —
// i.e. it FROZE the budget-swallowing defect into the contract (R258 measured 57344
// tokens for one block in one round). The classification must survive; the ladder must
// not be paid for it. The first rung is still escalated once (proving the error is
// still a *truncatedOutputError and not "empty body from model"), then the fallback
// fires because a doubled budget bought 0 → 0 bytes.
func TestF232EmptyAtCapBodyStillTruncated(t *testing.T) {
	prov := &truncatingProvider{} // empty, stop=max_tokens, outTok==maxOut
	c := newTruncationCompactor(prov, 8192)

	_, err := c.compress(context.Background(), newColdGraph(nil, nil), block{Members: []int64{1, 2}}, nil)
	if err == nil {
		t.Fatal("an empty at-cap body must still be an error")
	}
	var trunc *truncatedOutputError
	if !errors.As(err, &trunc) {
		t.Fatalf("empty at-cap body = %v, want *truncatedOutputError", err)
	}
	if got := prov.n(); got != 2 {
		t.Fatalf("calls = %d, want 2 (one escalation, then the swallowed-budget fallback); budgets=%v", got, prov.maxOuts())
	}
}

// A complete at-cap body must also yield the SAME DIGEST every round: if the block
// were left cold, this would loop forever without committing (R251's core finding).
func TestF232AtCapCompleteIsStableAcrossRounds(t *testing.T) {
	prov := &truncatingProvider{atCapComplete: true}
	c := newTruncationCompactor(prov, 8192)

	for round := 1; round <= 3; round++ {
		body, err := c.compress(context.Background(), newColdGraph(nil, nil), block{Members: []int64{1, 2}}, nil)
		if err != nil {
			t.Fatalf("round %d: %v", round, err)
		}
		if body == "" {
			t.Fatalf("round %d: empty body", round)
		}
	}
	if got := prov.n(); got != 3 {
		t.Fatalf("3 rounds made %d calls, want 3 (exactly 1 per round, no escalation); budgets=%v",
			got, prov.maxOuts())
	}
}

// The predicate must keep its empty-body arithmetic signal while the NON-empty
// branch is governed by stop_reason alone (F232/R251: that is the root fix).
func TestF232PredicateSignalSplit(t *testing.T) {
	// stop_reason is authoritative and never a false positive.
	if !stopReasonTruncated("max_tokens") || !stopReasonTruncated("length") {
		t.Fatal("max_tokens/length must count as reported truncation")
	}
	if stopReasonTruncated("end_turn") || stopReasonTruncated("stop") {
		t.Fatal("a normal stop reason must not be reported truncation")
	}
	// The arithmetic signal still stands for the EMPTY-body question.
	if !truncatedAtCap("end_turn", 8192, 8192) {
		t.Fatal("an empty body that consumed the whole cap must still be truncation")
	}
	if truncatedAtCap("end_turn", 3, 8192) {
		t.Fatal("a genuinely empty body with few tokens is not truncation")
	}
}

// The predicate itself: no hard-coded 1500 may reappear.
func TestF228TruncationPredicate(t *testing.T) {
	cases := []struct {
		name   string
		stop   string
		outTok int
		maxOut int
		want   bool
	}{
		{"provider says max_tokens", "max_tokens", 120, 8192, true},
		{"provider says length", "length", 120, 8192, true},
		// F232/R246: this row used to expect TRUE and thereby froze the false
		// positive into the contract. An EMPTY body at the cap is truncation (the
		// predicate answers the empty-body question); a non-empty one is governed by
		// stop_reason alone — see TestF232AtCapCompleteBodyIsNotTruncation.
		{"used the whole cap silently", "end_turn", 8192, 8192, true},
		{"over the cap", "end_turn", 9000, 8192, true},
		{"genuinely short", "end_turn", 3, 8192, false},
		{"just under the cap", "end_turn", 8000, 8192, false},
		{"no cap known", "end_turn", 9000, 0, false},
	}
	for _, tc := range cases {
		if got := truncatedAtCap(tc.stop, tc.outTok, tc.maxOut); got != tc.want {
			t.Errorf("%s: truncatedAtCap(%q,%d,%d) = %v, want %v",
				tc.name, tc.stop, tc.outTok, tc.maxOut, got, tc.want)
		}
	}
}

// nextTruncatedMaxOut must terminate for every starting point.
func TestF228NextTruncatedMaxOutTerminates(t *testing.T) {
	for _, start := range []int{0, 1, 100, 1500, 8192, 16384, 32768, 40000} {
		cur, steps := start, 0
		for {
			next, ok := nextTruncatedMaxOut(cur)
			if !ok {
				break
			}
			if next <= cur {
				t.Fatalf("start=%d stagnated: %d → %d", start, cur, next)
			}
			if next > compactMaxOutCeil {
				t.Fatalf("start=%d escalated above the ceiling: %d", start, next)
			}
			cur = next
			steps++
			if steps > 32 {
				t.Fatalf("start=%d did not terminate in 32 steps", start)
			}
		}
	}
}

// The env knob: a typo must NOT restore the 1500 defect (same rule as the other
// compaction knobs — the fix is the default, a typo keeps it).
func TestF228CompactMaxOutEnvKnob(t *testing.T) {
	cases := map[string]int{
		"":       defaultCompactMaxOut,
		"bogus":  defaultCompactMaxOut,
		"0":      defaultCompactMaxOut, // "no cap" is not a useful setting here
		"-5":     defaultCompactMaxOut,
		"4096":   4096,
		"999999": compactMaxOutCeil,
	}
	for raw, want := range cases {
		t.Setenv(compactMaxOutEnv, raw)
		if got := compactMaxOut(); got != want {
			t.Errorf("%s=%q → %d, want %d", compactMaxOutEnv, raw, got, want)
		}
	}
}

// 追加4 (R240): a cap below K must be clamped up, otherwise every emitted chunk can
// be sub-K and commitBlock discards them all — the F223 waste loop, restored by a
// mis-set environment variable.
func TestF228MaxBlockMembersBelowKIsClamped(t *testing.T) {
	k := defaultColdParams().K
	t.Setenv(compactionMaxBlockMembersEnv, "1")
	if got := compactionMaxBlockMembers(); got < k {
		t.Fatalf("%s=1 → %d, want at least K=%d (a smaller cap emits blocks commitBlock always discards)",
			compactionMaxBlockMembersEnv, got, k)
	}
	// 0 must still mean "cap off", and a sane value must pass through untouched.
	t.Setenv(compactionMaxBlockMembersEnv, "0")
	if got := compactionMaxBlockMembers(); got != 0 {
		t.Fatalf("%s=0 → %d, want 0 (cap disabled)", compactionMaxBlockMembersEnv, got)
	}
	t.Setenv(compactionMaxBlockMembersEnv, "32")
	if got := compactionMaxBlockMembers(); got != 32 {
		t.Fatalf("%s=32 → %d, want 32 unchanged", compactionMaxBlockMembersEnv, got)
	}
}
