package agent

import (
	"context"
	"sync/atomic"
	"testing"
	"time"
)

// F253 · R307's first finding: the parallel compress phase had TWO `break`s that
// never called deferRest(), while every other early-stop path does.
//
//	deferRest() call sites AFTER F253:
//	  1010  serial minor block loop   (ctx dead → rest of the batch deferred)
//	  1127  serial major block loop
//	  1678  parallel PHASE 1 prepare
//	  1704  parallel PHASE 2 pre-check      ← added by F253
//	  1737  parallel PHASE 2 post-slot re-check (F240) ← added by F253
//	  1834  parallel PHASE 3 commit
//
// Why it mattered: `deferred` is the flag the round line prints and the F248②
// per-exploration ledger counts as "rounds that stopped early and left work
// behind". R307 read 46/46 production rounds with deferred=0 — including rounds
// that provably DID break out (budget=exhausted, elapsed=5m0.001s, folded=0), i.e.
// the strongest "this round stopped early" signal was structurally dead in the
// default configuration (blockConc=3 > 1 ⇒ the parallel path). The serial path got
// it right; the parallel path — the only one production uses — did not.
//
// What deferRest() MEANS (and why it cannot over-report here): it is a pure
// boolean latch on the ROUND accumulator, set only on a branch that a `break`/early
// `return` has already decided to take. It records "this round is giving up on work
// it was chartered to do", NOT "some block failed": a block that merely timed out,
// errored, or was poisoned keeps the loop going and does NOT set it. Both breaks
// below are exactly that shape — the ctx is dead, so every remaining block would
// fail the same way and their compress is never even issued. So the flag reports a
// fact about the round, and the "false positive" risk is nil: the branches are
// unreachable unless the context is already cancelled.

// f253Deferred reads the round's deferred latch under its mutex.
func f253Deferred(stats *roundStats) bool {
	stats.mu.Lock()
	defer stats.mu.Unlock()
	return stats.deferred
}

// f253WindowOpens reads the F240 window counter, used here only to prove WHICH
// break fired (openWindow is called on the post-slot re-check alone).
func f253WindowOpens(stats *roundStats) int {
	stats.mu.Lock()
	defer stats.mu.Unlock()
	return stats.windowOpens
}

// f253ArmedCtx reports the round ctx as cancelled once the parallel commit phase
// has recorded its concurrency. This is the DETERMINISTIC way to reach the
// pre-check break:
//
//	setBlockConc() runs on the first line of phase 2, after phase 1's ctx checks
//	have all passed, so "Err() != nil once blockConc is set" can only be observed
//	by a phase-2 check — the pre-check at the top of the loop, or the post-slot
//	re-check. With every slot free (blockConc >= len(tasks)) the loop never parks on
//	`sem <-`, so the FIRST iteration's pre-check is the check that sees it. No
//	timing, no sleep, no scheduler luck.
//
// It decouples Done() from the armed state on purpose: the goal is a round whose
// BUDGET is spent (Err() != nil, the only condition the two breaks test), not a
// half-cancelled context whose other machinery also fires mid-test.
type f253ArmedCtx struct {
	base  context.Context
	stats *roundStats
}

func (c *f253ArmedCtx) Deadline() (time.Time, bool) { return c.base.Deadline() }
func (c *f253ArmedCtx) Done() <-chan struct{}       { return c.base.Done() }
func (c *f253ArmedCtx) Value(k any) any             { return c.base.Value(k) }
func (c *f253ArmedCtx) Err() error {
	if c.stats.blockConcOrZero() != 0 {
		return context.DeadlineExceeded
	}
	return nil
}

// blockConcOrZero reads the recorded concurrency under the round mutex.
func (r *roundStats) blockConcOrZero() int {
	if r == nil {
		return 0
	}
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.blockConc
}

// TestF253DeferredSetOnPhase2PreCheckBreak is the RED/GREEN case for the
// PRE-CHECK break (the top of the compress loop).
//
// RED (before F253): the break leaves every block unfolded for the next round, yet
// the round reports deferred=false — so the ledger counts it as a round that
// finished its work.
// GREEN: deferred=true, and windowOpens stays 0, which proves it was the pre-check
// (not the F240 post-slot re-check) that fired.
func TestF253DeferredSetOnPhase2PreCheckBreak(t *testing.T) {
	ts, _ := f212NewTask(t, "f253-precheck")
	blocks, g, nodeByID, cvers, hot := f212ColdBlocks(t, ts, 3)

	prov := &f212Provider{}
	c := NewCompactor(prov, "test-model")
	c.blockConc = len(blocks) // every slot free ⇒ the loop never parks on `sem <-`
	c.blockTimeout = 0

	stats := newRoundStats("minor")
	stats.setBlocks(len(blocks))

	base := withRoundStats(context.Background(), stats)
	c.foldBlocksParallel(&f253ArmedCtx{base: base, stats: stats}, ts, g, blocks, nodeByID, cvers,
		func(b block) int { return 1 }, hot)

	if opens := f253WindowOpens(stats); opens != 0 {
		t.Fatalf("windowOpens=%d: this test must exercise the PRE-CHECK break, but the post-slot "+
			"re-check fired instead — the fixture is wrong, not the fix", opens)
	}
	if !f253Deferred(stats) {
		t.Fatal("deferred=false on a round whose pre-check found the budget spent and left every block " +
			"unfolded: the strongest 'this round stopped early' signal is dead on the only path " +
			"production uses (R307: 46/46 rounds, blockConc=3) — the serial path and phase 1 both set it")
	}
	if got := atomic.LoadInt32(&prov.calls); got != 0 {
		t.Fatalf("provider saw %d compress call(s) although the pre-check fired before any launch: "+
			"the fixture did not reach the intended break", got)
	}
}

// TestF253DeferredSetOnPostSlotRecheckBreak is the RED/GREEN case for the F240
// re-check break — the shape R307 measured in production (a 5m round whose budget
// died while blocks were queued behind the slots).
//
// Deterministic construction (same as the F248② window test): blockConc=2 with four
// blocks; the first wave holds both slots inside the provider, the round budget is
// cancelled while the loop is parked on `sem <-`, and the slots free only when the
// in-flight compresses observe the dead ctx. At the instant the loop acquires a
// slot the budget is provably already spent, so the post-slot re-check must fire.
//
// RED: windowOpens>0 (the break is taken) but deferred=false.
// GREEN: both.
func TestF253DeferredSetOnPostSlotRecheckBreak(t *testing.T) {
	ts, _ := f212NewTask(t, "f253-recheck")
	blocks, g, nodeByID, cvers, hot := f212ColdBlocks(t, ts, 4)

	prov := &f212Provider{delayFor: func(string) time.Duration { return 200 * time.Millisecond }}
	c := NewCompactor(prov, "test-model")
	c.blockConc = 2
	c.blockTimeout = 30 * time.Second

	stats := newRoundStats("major")
	stats.setBlocks(len(blocks))

	ctx, cancel := context.WithCancel(context.Background())
	ctx = withRoundStats(ctx, stats)
	defer cancel()
	go func() {
		time.Sleep(50 * time.Millisecond) // budget dies while both slots are held
		cancel()
	}()

	c.foldBlocksParallel(ctx, ts, g, blocks, nodeByID, cvers, func(b block) int { return 1 }, hot)

	if opens := f253WindowOpens(stats); opens == 0 {
		t.Fatal("windowOpens=0: the post-slot re-check never fired, so this round did not exercise the " +
			"break this test is about (see TestF248F240RealPathCountsWindowOpen for the fixture's own proof)")
	}
	if !f253Deferred(stats) {
		t.Fatal("deferred=false on a round that broke out of the compress loop with blocks still " +
			"unfolded: the F248② ledger cannot count it, which is exactly R307's 46/46 deferred=0")
	}
}

// TestF253DeferredStaysFalseOnCleanRound is scenario ③: the latch must NOT be set
// by a round that finishes its work. Both breaks above are the only new call sites,
// and neither is reachable while the ctx is alive, so a normal round reports
// deferred=false exactly as before F253.
func TestF253DeferredStaysFalseOnCleanRound(t *testing.T) {
	ts, _ := f212NewTask(t, "f253-clean")
	blocks, g, nodeByID, cvers, hot := f212ColdBlocks(t, ts, 3)

	prov := &f212Provider{}
	c := NewCompactor(prov, "test-model")
	c.blockConc = 2
	c.blockTimeout = 30 * time.Second

	stats := newRoundStats("minor")
	stats.setBlocks(len(blocks))
	ctx, cancel := context.WithTimeout(withRoundStats(context.Background(), stats), 60*time.Second)
	defer cancel()

	c.foldBlocksParallel(ctx, ts, g, blocks, nodeByID, cvers, func(b block) int { return 1 }, hot)

	if f253Deferred(stats) {
		t.Fatal("deferred=true on a round that neither broke out nor ran out of budget: the flag would " +
			"stop meaning 'stopped early' and start meaning 'a parallel round happened'")
	}
	if folded := func() int { stats.mu.Lock(); defer stats.mu.Unlock(); return stats.folded }(); folded != len(blocks) {
		t.Fatalf("folded=%d, want %d: this test's premise is a round that completed its work", folded, len(blocks))
	}
}
