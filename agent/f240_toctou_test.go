package agent

import (
	"context"
	"iter"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// F240 · R268: the sem<- TOCTOU that burns exactly blockConc+1 slots per round.
//
// The production shape (R268, exp14, 7 rounds): failed=4 EVERY round, constants
// 2549/1234/847/1324 B payloads, zero 32K-tier calls. The "4" is not a property of
// the blocks — it is `blockConc` in flight + one more admitted through this window:
//
//	for i := range tasks {
//	    if ctx.Err() != nil { break }   // ← checked EARLY...
//	    wg.Add(1)
//	    sem <- struct{}{}               // ← ...then BLOCKS here for a whole p90≈55s
//	    go func(i int) { ... compressBlock(ctx, ...) }   // ctx expired ⇒ fails at once
//	}
//
// sem is a buffered channel, but the send still blocks while every slot is held by
// an in-flight compress, so the pre-check is STALE by the time the slot arrives.
// The goroutine is then started on a dead ctx: its LLM call fails immediately
// ("failed after 0s", latency_ms=0) and the slot is spent on nothing.
//
// This test does not depend on a race being won by luck. The slot the loop waits
// for is only ever released BY the round deadline firing (each in-flight compress
// observes ctx.Done and returns), so at the instant the loop acquires it the ctx is
// provably already dead. That is the deterministic production window.

// f240Provider records calls that STARTED on an already-cancelled ctx — the exact
// wasted work this fix removes — and can hold one wave of calls for a fixed delay.
type f240Provider struct {
	mu sync.Mutex
	// deadStarts counts Complete entries taken with ctx.Err() != nil. Pre-fix a
	// queued block reaches here; post-fix nothing does.
	deadStarts  int
	deadElapsed []time.Duration
	// slowMarkers are member ids rendered into the prompt; a block containing one
	// is "slow" (holds its slot until the round budget fires).
	slowMarkers []int64
	inflight    int
	maxSeen     int
}

func (p *f240Provider) reset() (maxSeen int) {
	p.mu.Lock()
	defer p.mu.Unlock()
	maxSeen = p.maxSeen
	p.maxSeen, p.inflight = 0, 0
	return maxSeen
}

func (p *f240Provider) dead() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.deadStarts
}

func (p *f240Provider) Stream(_ context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "digest body"}, nil)
	}
}

func (p *f240Provider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	start := time.Now()
	var prompt strings.Builder
	for _, m := range req.Messages {
		for _, part := range m.Content {
			prompt.WriteString(part.Text)
		}
	}
	slow := false
	for _, id := range p.slowMarkers {
		if strings.Contains(prompt.String(), "#"+strconv.FormatInt(id, 10)) {
			slow = true
			break
		}
	}
	p.mu.Lock()
	if err := ctx.Err(); err != nil {
		p.deadStarts++
		p.deadElapsed = append(p.deadElapsed, time.Since(start))
		p.mu.Unlock()
		// A real transport fails this way too: it hands the cancellation back.
		return llm.Message{}, "", llm.Usage{}, err
	}
	p.inflight++
	if p.inflight > p.maxSeen {
		p.maxSeen = p.inflight
	}
	p.mu.Unlock()
	defer func() {
		p.mu.Lock()
		p.inflight--
		p.mu.Unlock()
	}()

	if slow {
		select {
		case <-ctx.Done():
			return llm.Message{}, "", llm.Usage{}, ctx.Err()
		case <-time.After(30 * time.Second): // never reached: the round budget fires first
		}
	}
	if d := 60 * time.Millisecond; true {
		select { // a small non-zero delay so concurrency is observable in round 2
		case <-time.After(d):
		case <-ctx.Done():
			return llm.Message{}, "", llm.Usage{}, ctx.Err()
		}
	}
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("digest body")}}, "end_turn", llm.Usage{}, nil
}

// TestF240NoBlockStartsOnDeadCtxAfterSlotAdmission is the red/green for the TOCTOU.
//
// Setup mirrors production's constants: blockConc=3, six blocks, the FIRST WAVE of
// three is slow, and the round budget is short. The three slow blocks hold every
// slot until the budget fires; blocks 4..6 are queued on sem<- from t≈0.
//
//	RED  (no re-check after sem<-): block 4 is admitted when a slot frees at the
//	     deadline, sees a dead ctx, is `go`'d anyway, and its Complete call fails in
//	     0s. failed = 3 in-flight + 1 wasted = 4 — R268's measured constant. dead = 1.
//	GREEN: block 4's re-check returns the slot and breaks. failed = 3 (only the
//	     blocks that genuinely died inside their own compress), dead = 0.
//
// The slot/wg accounting is asserted directly: a leaked wg.Done hangs wg.Wait (the
// test would time out), a double `<-sem` blocks forever on the now-drained channel,
// and round 2 re-runs at full blockConc on the SAME compactor to prove nothing was
// left corrupted.
func TestF240NoBlockStartsOnDeadCtxAfterSlotAdmission(t *testing.T) {
	const conc, n = 3, 6
	ts, _ := f212NewTask(t, "f240-toctou")
	blocks, g, nodeByID, cvers, hot := f212ColdBlocks(t, ts, n)

	prov := &f240Provider{slowMarkers: []int64{
		blocks[0].Members[0], blocks[1].Members[0], blocks[2].Members[0],
	}}
	c := NewCompactor(prov, "test-model")
	c.blockConc = conc
	c.blockTimeout = 0 // let ONLY the round budget bound a block (pre-F212 shape)

	stats := newRoundStats("minor")
	stats.setBlocks(n)

	// --- Round 1: budget dies while the first wave holds every slot.
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	ctx = withRoundStats(ctx, stats)

	start := time.Now()
	c.foldBlocksParallel(ctx, ts, g, blocks, nodeByID, cvers,
		func(b block) int { return 1 }, hot)
	elapsed := time.Since(start)

	// wg.Wait() must have returned without a leaked counter, and promptly: the round
	// is bounded by a 250ms budget, so a hang means wg/ slot accounting is broken.
	if elapsed > 5*time.Second {
		t.Fatalf("foldBlocksParallel took %v — wg.Wait() or the slot accounting hung", elapsed)
	}
	if got := prov.dead(); got != 0 {
		detail := ""
		for _, d := range prov.deadElapsed {
			detail += " " + d.Round(time.Millisecond).String()
		}
		t.Fatalf("TOCTOU STILL PRESENT: %d block(s) started a compress on an already-expired round ctx "+
			"(latency:%s) — R268 measured exactly blockConc+1 = %d per round on exp14",
			got, detail, conc+1)
	}

	stats.mu.Lock()
	failed, folded := stats.failed, stats.folded
	stats.mu.Unlock()
	// Only the three blocks that were ALREADY inside their compress may fail on the
	// round budget. A 4th failure is the wasted admission.
	if failed != conc {
		t.Fatalf("failed=%d, want %d (only the in-flight wave): a surplus failure is the wasted slot R268 measured", failed, conc)
	}
	if folded != 0 {
		t.Fatalf("folded=%d on a round whose budget died during compression, want 0", folded)
	}
	// NOT asserted here: stats.deferred. On this path it is legitimately false both
	// before and after the fix — Phase 3 walks the tasks, sees every body nil and
	// `continue`s, so it never reaches the deferRest() call that sets the flag. That
	// is a pre-existing asymmetry between the parallel and serial paths, unrelated to
	// this TOCTOU and left untouched on purpose.
	// Blocks 4..6 must be left cold for the next round, not folded on a dead ctx.
	covered, err := ts.CoveredMembers()
	if err != nil {
		t.Fatal(err)
	}
	for i := conc; i < n; i++ {
		for _, m := range blocks[i].Members {
			if _, ok := covered[m]; ok {
				t.Fatalf("block %d member %d was folded although its admission raced a dead ctx", i, m)
			}
		}
	}

	// --- Round 2: same compactor, generous budget. Proves the slot and wg accounting
	// from the break path left nothing behind: blockConc still admits `conc` calls
	// at once and all n blocks fold. The slow markers are cleared so this round is
	// fast and its concurrency reading is not distorted by 30s holds.
	prov.mu.Lock()
	prov.slowMarkers = nil
	prov.mu.Unlock()
	prov.reset()
	stats2 := newRoundStats("minor")
	stats2.setBlocks(n)
	ctx2, cancel2 := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel2()
	ctx2 = withRoundStats(ctx2, stats2)
	c.foldBlocksParallel(ctx2, ts, g, blocks, nodeByID, cvers,
		func(b block) int { return 1 }, hot)

	if got := prov.dead(); got != 0 {
		t.Fatalf("round 2 started %d compress(es) on a dead ctx", got)
	}
	if seen := prov.reset(); seen < 2 {
		t.Fatalf("round 2 reached only %d concurrent calls — the break path damaged blockConc (want >= 2, conc=%d)", seen, conc)
	}
	stats2.mu.Lock()
	folded2, failed2 := stats2.folded, stats2.failed
	stats2.mu.Unlock()
	if folded2 != n || failed2 != 0 {
		t.Fatalf("round 2 folded=%d failed=%d, want folded=%d failed=0 — the previous break path left state behind", folded2, failed2, n)
	}
}

// TestF240NormalPathIsUnchanged pins that the re-check is a no-op whenever the round
// still has budget: no block is dropped, no slot is over-released, and concurrency
// is exactly blockConc. This is the "⑤ 正常路径不变" half — without it the fix could
// pass the test above by simply narrowing concurrency.
func TestF240NormalPathIsUnchanged(t *testing.T) {
	const conc, n = 3, 9
	ts, _ := f212NewTask(t, "f240-normal")
	blocks, g, nodeByID, cvers, hot := f212ColdBlocks(t, ts, n)

	prov := &f240Provider{} // nothing slow: every call returns well inside the budget
	c := NewCompactor(prov, "test-model")
	c.blockConc = conc
	c.blockTimeout = 30 * time.Second

	stats := newRoundStats("minor")
	stats.setBlocks(n)
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	ctx = withRoundStats(ctx, stats)

	c.foldBlocksParallel(ctx, ts, g, blocks, nodeByID, cvers,
		func(b block) int { return 1 }, hot)

	if got := prov.dead(); got != 0 {
		t.Fatalf("%d compress(es) started on a dead ctx on a healthy round", got)
	}
	seen := prov.reset()
	if seen != conc {
		t.Fatalf("healthy round reached %d concurrent calls, want exactly blockConc=%d — the re-check must not change concurrency", seen, conc)
	}
	stats.mu.Lock()
	folded, failed := stats.folded, stats.failed
	stats.mu.Unlock()
	if folded != n || failed != 0 {
		t.Fatalf("healthy round folded=%d failed=%d, want folded=%d failed=0", folded, failed, n)
	}
}
