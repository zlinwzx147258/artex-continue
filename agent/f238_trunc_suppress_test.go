package agent

// F238 · two defects R258 proved in F232, both about what happens when a block is
// too large for the compactor's output ceiling.
//
// DEFECT 1 — THE FALLBACK PREDICATE WAS A CONJUNCTION.
//
//	compress() climbs a bounded ladder (8192 → 16384 → 32768). It used to stop early
//	when `trunc.outTok <= prev.outTok && len(trunc.body) <= len(prev.body)`.
//	On a budget-swallowing provider — empty body, outTok pinned to the cap, exactly
//	the MiniMax-M3.1-Flash shape that produced production's five "empty body" lines —
//	the two components move in OPPOSITE directions as the cap rises: outTok climbs with
//	the cap while len(body) stays 0. An AND needs BOTH to stop, so the fallback never
//	fired: every block paid the whole ladder, 57344 tokens in one round (b21's
//	equivalent was 4500 — 12.7×). R258's tests C8/C10 reproduced it.
//
//	The fix keys the fallback on len(body) ALONE: the question is "did a larger budget
//	buy more TEXT?", and outTok measures budget CONSUMED, not text BOUGHT. Tokens
//	rising while text stays flat is the definition of buying nothing.
//
// DEFECT 2 — TRUNCATION WAS NEVER REMEMBERED ACROSS ROUNDS.
//
//	handleCompressError's truncatedOutputError branch logged and returned: no poison,
//	no counter. So prepareBlock's poison check never matched and the SAME block was
//	re-selected by the very next round, re-paying the whole ladder, never committing a
//	digest — R251's original finding, unfixed by F232's in-round bound. R258: the
//	second-order fallback "only bounds calls within one round; it does not change
//	cross-round behaviour".
//
//	The fix is a SEPARATE table (truncSuppress) counting CONSECUTIVE rounds per
//	signature; at N (default 3) it suppresses the block for a short independent TTL.
//	It cannot reuse the poison map: clearPoisonOnSuccess deletes poison records the
//	moment any neighbour commits, which would erase this suppression every round —
//	the exact R212 P2 shape (5 rounds → 5 releases) that table already had to fix.

import (
	"context"
	"errors"
	"strconv"
	"strings"
	"testing"
	"time"
)

// The budget-swallowing shape from R258/C8+C10 is truncatingProvider's DEFAULT: empty
// body, stop_reason=max_tokens, and OutputTokens equal to the requested cap (so outTok
// grows 1:1 with the cap, 8192 → 16384 → 32768, while len(body) stays 0). No new
// provider type is needed; the tests below state that invariant explicitly.

// --- DEFECT 1: the fallback predicate -------------------------------------------

// R258/C8 — RED: the swallowing provider climbed all three rungs and burned
// 8192+16384+32768 = 57344 tokens for one block in one round.
//
// GREEN: the FIRST rung is still escalated once (so the error stays classified as a
// truncation rather than being swallowed), then the fallback fires because a doubled
// budget bought 0 → 0 bytes. Total cost 8192+16384 = 24576, and — because F238's
// cross-round suppression now also applies — at most one such round before the block
// is suppressed.
func TestF238SwallowedBudgetStopsEscalating(t *testing.T) {
	prov := &truncatingProvider{} // empty body, stop=max_tokens, outTok==maxOut
	c := newTruncationCompactor(prov, 8192)

	_, err := c.compress(context.Background(), newColdGraph(nil, nil), block{Members: []int64{1, 2}}, nil)
	if err == nil {
		t.Fatal("a swallowed budget must still fail, not return an empty digest")
	}
	var trunc *truncatedOutputError
	if !errors.As(err, &trunc) {
		t.Fatalf("err = %v, want *truncatedOutputError (still classified as truncation)", err)
	}
	outs := prov.maxOuts()
	if len(outs) != 2 {
		t.Fatalf("swallowed budget made %d calls (budgets=%v), want 2 — the AND predicate let it reach the ceiling at 3 calls / 57344 tokens", len(outs), outs)
	}
	if outs[0] != 8192 || outs[1] != 16384 {
		t.Fatalf("budgets = %v, want [8192 16384]: the first rung is escalated, the second must not be paid", outs)
	}
	// The RED number itself, pinned so a regression is quantified, not just detected.
	burned := 0
	for _, o := range outs {
		burned += o
	}
	if burned >= 57344 {
		t.Fatalf("burned %d tokens on a body that will never appear (R258's RED figure was 57344)", burned)
	}
}

// The predicate must compare TEXT VOLUME, not tokens. This is the unit-level statement
// of the fix: a pair of errors whose outTok RISES while len(body) stays flat must stop.
func TestF238FallbackIgnoresTokenGrowth(t *testing.T) {
	prev := &truncatedOutputError{maxOut: 8192, reason: "max_tokens", outTok: 8192}
	cur := &truncatedOutputError{maxOut: 16384, reason: "max_tokens", outTok: 16384}

	// The OLD condition: both components must be non-increasing, so this pair (tokens
	// up, text flat) slipped through. It must now be recognised as "bought nothing".
	oldWouldStop := cur.outTok <= prev.outTok && len(cur.body) <= len(prev.body)
	if oldWouldStop {
		t.Fatal("test premise broken: the old AND condition was expected to NOT fire here")
	}
	if !(len(cur.body) <= len(prev.body)) {
		t.Fatal("the new condition (len(body) alone) must fire: 0 ≤ 0 bytes bought")
	}

	// And the opposite shape — text really did grow — must keep escalating.
	grown := &truncatedOutputError{maxOut: 16384, reason: "max_tokens", outTok: 16384, body: strings.Repeat("字", 200)}
	if len(grown.body) <= len(prev.body) {
		t.Fatal("a body that grew must not be treated as 'bought no more text'")
	}
}

// A NON-EMPTY body that does not grow must also stop the ladder (strict non-increase,
// no tolerance band). R258's design note asked whether 10 → 12 bytes counts as
// progress; it does not: +2 bytes for +8192 tokens of budget is waste, and a
// percentage band would let noise keep the ladder climbing every rung.
func TestF238NonGrowingBodyStopsLadder(t *testing.T) {
	prov := &truncatingProvider{textAtCap: true} // fixed-length truncated body
	c := newTruncationCompactor(prov, 8192)

	_, err := c.compress(context.Background(), newColdGraph(nil, nil), block{Members: []int64{1, 2}}, nil)
	if err == nil {
		t.Fatal("a truncated body must never be returned as a digest")
	}
	if got := prov.n(); got != 2 {
		t.Fatalf("calls = %d (budgets=%v), want 2: identical-length text at every rung must stop escalation", got, prov.maxOuts())
	}
}

// DEFECT 1 must not break the case it exists to serve: when the cap really IS binding,
// text grows with it and the ladder must still climb to the ceiling.
func TestF238GrowingTextStillEscalates(t *testing.T) {
	prov := &truncatingProvider{growingText: true}
	c := newTruncationCompactor(prov, 8192)

	_, err := c.compress(context.Background(), newColdGraph(nil, nil), block{Members: []int64{1, 2}}, nil)
	if err == nil {
		t.Fatal("expected truncation at every rung")
	}
	outs := prov.maxOuts()
	want := []int{8192, 16384, 32768}
	if len(outs) != len(want) {
		t.Fatalf("budgets = %v, want %v (growing text justifies every rung)", outs, want)
	}
}

// --- DEFECT 2: cross-round suppression ------------------------------------------

// f238StreakCompactor builds a compactor with a pinned streak/TTL and NO DB (the
// suppression bookkeeping is pure memory; only the logging path touches ts).
func f238StreakCompactor(t *testing.T, prov *truncatingProvider, streak int, ttl time.Duration) *Compactor {
	t.Helper()
	c := newTruncationCompactor(prov, 8192)
	c.truncStreak = streak
	c.truncTTL = ttl
	return c
}

// R258's core complaint: "every round 3 calls, never stops". The streak must NOT arm
// on the first truncation — "不能一遇截断就 poison" — and must arm only at N.
func TestF238StreakArmsOnlyAfterConsecutiveRounds(t *testing.T) {
	prov := &truncatingProvider{}
	c := f238StreakCompactor(t, prov, 3, time.Hour)
	ts, _ := f212NewTask(t, "f238-streak")
	b := block{Members: []int64{1, 2}}
	sig := blockSignature(b, map[int64]int{1: 0, 2: 0})
	trunc := &truncatedOutputError{maxOut: 32768, reason: "max_tokens", outTok: 32768}

	for round := 1; round <= 2; round++ {
		c.noteTruncation(sig, ts, b, trunc)
		if _, suppressed := c.truncSuppressed(sig); suppressed {
			t.Fatalf("round %d: suppressed after only %d round(s) — a single truncation must never suppress (the block may fit once neighbours fold)", round, round)
		}
	}

	// The third consecutive round arms it.
	c.noteTruncation(sig, ts, b, trunc)
	remain, suppressed := c.truncSuppressed(sig)
	if !suppressed {
		t.Fatalf("round 3: streak reached N=%d but the block was not suppressed — R251's every-round ladder is back", c.truncStreak)
	}
	if remain <= 0 || remain > time.Hour {
		t.Fatalf("remaining window = %v, want >0 and ≤ the configured TTL %v", remain, time.Hour)
	}
}

// A success in between must reset the streak, so a block that truncates once per
// several rounds is never suppressed: the grouping changed, so the size problem is
// not the same fact any more.
func TestF238SuccessResetsStreak(t *testing.T) {
	prov := &truncatingProvider{}
	c := f238StreakCompactor(t, prov, 3, time.Hour)
	ts, _ := f212NewTask(t, "f238-reset")
	b := block{Members: []int64{3, 4}}
	sig := blockSignature(b, map[int64]int{3: 0, 4: 0})
	trunc := &truncatedOutputError{maxOut: 32768, reason: "max_tokens", outTok: 32768}

	c.noteTruncation(sig, ts, b, trunc)
	c.noteTruncation(sig, ts, b, trunc)
	c.clearTruncStreakOnSuccess(sig) // it compressed this round
	for round := 1; round <= 2; round++ {
		c.noteTruncation(sig, ts, b, trunc)
		if _, suppressed := c.truncSuppressed(sig); suppressed {
			t.Fatalf("round %d after a success: suppressed — the streak did not reset", round)
		}
	}
}

// THE ISOLATION REQUIREMENT. clearPoisonOnSuccess (F216) clears poison records on any
// neighbour success. If the suppression lived in that table it would be erased every
// round — R212 P2's measured shape. This pins that an armed suppression survives it.
func TestF238SuppressionSurvivesClearPoisonOnSuccess(t *testing.T) {
	prov := &truncatingProvider{}
	c := f238StreakCompactor(t, prov, 1, time.Hour) // streak 1: arm on the first note
	ts, _ := f212NewTask(t, "f238-isolation")
	b := block{Members: []int64{5, 6}}
	sig := blockSignature(b, map[int64]int{5: 0, 6: 0})

	c.noteTruncation(sig, ts, b, &truncatedOutputError{maxOut: 32768, reason: "max_tokens", outTok: 32768})
	if _, suppressed := c.truncSuppressed(sig); !suppressed {
		t.Fatal("precondition: the suppression should be armed with streak=1")
	}

	// A neighbouring block succeeded (the F216 recovery signal).
	c.clearPoisonOnSuccess(time.Now().Add(time.Hour))

	if _, suppressed := c.truncSuppressed(sig); !suppressed {
		t.Fatal("clearPoisonOnSuccess erased the truncation suppression — this is why it must NOT live in the poison table (R212 P2: one release per round, forever)")
	}
}

// The TTL must expire back into exactly ONE probe, and the expired record must START
// A FRESH STREAK — otherwise the next truncation re-arms immediately and the block
// never gets its probe (the failure mode the TTL exists to prevent).
func TestF238SuppressionExpiresThenReArmsFresh(t *testing.T) {
	prov := &truncatingProvider{}
	c := f238StreakCompactor(t, prov, 3, 10*time.Millisecond)
	ts, _ := f212NewTask(t, "f238-ttl")
	b := block{Members: []int64{7, 8}}
	sig := blockSignature(b, map[int64]int{7: 0, 8: 0})
	trunc := &truncatedOutputError{maxOut: 32768, reason: "max_tokens", outTok: 32768}

	for i := 0; i < 3; i++ {
		c.noteTruncation(sig, ts, b, trunc)
	}
	if _, suppressed := c.truncSuppressed(sig); !suppressed {
		t.Fatal("precondition: expected the suppression to be armed")
	}

	time.Sleep(20 * time.Millisecond)

	if _, suppressed := c.truncSuppressed(sig); suppressed {
		t.Fatal("the suppression did not expire: the block would never be probed again")
	}
	// Fresh streak: ONE more truncation must not immediately re-suppress.
	c.noteTruncation(sig, ts, b, trunc)
	if _, suppressed := c.truncSuppressed(sig); suppressed {
		t.Fatal("the expired streak was reused: the block was re-suppressed by a single new truncation")
	}
}

// ARTEX_COMPACT_TRUNC_STREAK=0 is the documented revert path and must actually work
// (F220's lesson: a knob that is resolved but never honoured is dead code).
func TestF238StreakKnobCanDisable(t *testing.T) {
	if got := compactionTruncStreak(); got != defaultCompactTruncStreak {
		t.Fatalf("default streak = %d, want %d", got, defaultCompactTruncStreak)
	}
	t.Setenv(compactTruncStreakEnv, "0")
	if got := compactionTruncStreak(); got != truncStreakDisabled {
		t.Fatalf("%s=0 → %d, want the disabled sentinel %d", compactTruncStreakEnv, got, truncStreakDisabled)
	}

	c := newTruncationCompactor(&truncatingProvider{}, 8192)
	c.truncStreak = truncStreakDisabled
	if n := c.truncStreakOr(); n != 0 {
		t.Fatalf("disabled compactor reports streak %d, want 0", n)
	}
	// With the mechanism off, noting a truncation must never arm anything.
	ts, _ := f212NewTask(t, "f238-off")
	b := block{Members: []int64{9, 10}}
	sig := blockSignature(b, map[int64]int{9: 0, 10: 0})
	for i := 0; i < 5; i++ {
		c.noteTruncation(sig, ts, b, &truncatedOutputError{maxOut: 32768, reason: "max_tokens", outTok: 32768})
	}
	if _, suppressed := c.truncSuppressed(sig); suppressed {
		t.Fatal("the mechanism was disabled by the knob but the block was suppressed anyway")
	}
}

// A typo must not silently disable the fix (same contract as the other knobs).
func TestF238StreakKnobRejectsBogusValues(t *testing.T) {
	for _, raw := range []string{"bogus", "-5", ""} {
		t.Setenv(compactTruncStreakEnv, raw)
		if got := compactionTruncStreak(); got != defaultCompactTruncStreak {
			t.Errorf("%s=%q → %d, want the default %d (a typo must not disable the fix)",
				compactTruncStreakEnv, raw, got, defaultCompactTruncStreak)
		}
	}
	t.Setenv(compactTruncStreakEnv, "9999")
	if got := compactionTruncStreak(); got != maxCompactTruncStreakClamp {
		t.Errorf("%s=9999 → %d, want the clamp %d (a huge streak means 'never suppress')",
			compactTruncStreakEnv, got, maxCompactTruncStreakClamp)
	}
	t.Setenv(compactTruncStreakEnv, "5")
	if got := compactionTruncStreak(); got != 5 {
		t.Errorf("%s=5 → %d, want 5", compactTruncStreakEnv, got)
	}
}

// The table must be BOUNDED (requirement ⑦): signature churn cannot grow it forever.
func TestF238SuppressMapIsBounded(t *testing.T) {
	prov := &truncatingProvider{}
	c := f238StreakCompactor(t, prov, 1, time.Nanosecond) // arm immediately, expire at once
	ts, _ := f212NewTask(t, "f238-bound")
	b := block{Members: []int64{11, 12}}
	trunc := &truncatedOutputError{maxOut: 32768, reason: "max_tokens", outTok: 32768}

	for i := 0; i < maxTruncSuppressed+50; i++ {
		c.noteTruncation(f238SigForTest(i), ts, b, trunc)
	}
	c.mu.Lock()
	size := len(c.truncSuppress)
	c.mu.Unlock()
	if size > maxTruncSuppressed {
		t.Fatalf("suppression map grew to %d entries, above the bound %d", size, maxTruncSuppressed)
	}
}

// f238SigForTest makes a distinct, valid signature per index without touching a DB.
func f238SigForTest(i int) string {
	return "f238-sig-" + strings.Repeat("x", i%7) + "-" + strconv.Itoa(i)
}

// --- normal blocks are untouched (scenario ④) -----------------------------------

// A healthy block must make exactly one call and must never enter the truncation
// tables: the fix must be invisible on the happy path.
func TestF238NormalBlockUnchanged(t *testing.T) {
	prov := &truncatingProvider{succeedAt: 1}
	c := f238StreakCompactor(t, prov, 3, time.Hour)

	body, err := c.compress(context.Background(), newColdGraph(nil, nil), block{Members: []int64{13, 14}}, nil)
	if err != nil {
		t.Fatalf("healthy compress failed: %v", err)
	}
	if body == "" {
		t.Fatal("healthy compress returned an empty body")
	}
	if got := prov.n(); got != 1 {
		t.Fatalf("healthy block made %d calls, want 1", got)
	}
	c.mu.Lock()
	n := len(c.truncSuppress)
	c.mu.Unlock()
	if n != 0 {
		t.Fatalf("a healthy block created %d truncation-suppression entries, want 0", n)
	}
}

// --- the call-count/round-count divisor ----------------------------------------

// noteTruncation is called ONCE per block per round (from handleCompressError, after
// the ladder exhausts), which is what makes the streak count ROUNDS. This pins the
// invariant that the ladder's per-round call budget is the value documented next to
// the streak, so the two cannot drift apart silently.
func TestF238LadderCallBudgetMatchesDocumentedConstant(t *testing.T) {
	// Simulate the ladder exactly as compress() spends it: one call per rung, starting at
	// the default budget, and one final call at the ceiling (nextTruncatedMaxOut returns
	// ok=false only AFTER the ceiling call has been made). 8192, 16384, 32768 → 3 calls.
	calls := 1
	for cur := defaultCompactMaxOut; ; {
		next, ok := nextTruncatedMaxOut(cur)
		if !ok {
			break // this rung WAS paid; the ceiling refuses a further one
		}
		cur = next
		calls++
	}
	if calls != compactTruncLadderCalls {
		t.Fatalf("the ladder spends %d calls per round, but compactTruncLadderCalls says %d — the streak's round semantics depend on this",
			calls, compactTruncLadderCalls)
	}
}
