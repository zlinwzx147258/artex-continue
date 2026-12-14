package agent

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"iter"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// F212 · per-block timeout + bounded parallel compression.
//
// R191's finding: one block's LLM call can consume the whole shared 300s maxDur
// budget (two calls measured at 299.8s/299.6s), and because blocks run strictly
// serially that single block starves every block behind it — the round ends with
// no digest at all. These tests pin the two fixes:
//
//	① a slow block is bounded by its OWN deadline, is skipped, and the REST of
//	  the round still folds (red: the round dies with the slow block);
//	② independent blocks compress concurrently (red: N × latency); and the
//	  digests produced are identical to the serial path.

// f212Provider is a scriptable provider: per-call delay keyed by a marker in the
// prompt, plus a counter of in-flight calls used to observe concurrency.
type f212Provider struct {
	mu sync.Mutex
	// delayFor picks the delay for a request based on its rendered prompt. The
	// block's member ids appear in the prompt, so a test can make exactly one
	// block slow.
	delayFor func(prompt string) time.Duration
	// calls counts total Complete invocations; inflight tracks max concurrency.
	calls    int32
	inflight int32
	maxSeen  int32
}

// Stream satisfies llm.Provider; the compactor only uses Complete, so this path
// is never exercised by these tests and yields a single empty delta.
func (p *f212Provider) Stream(_ context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "digest body"}, nil)
	}
}

func (p *f212Provider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	atomic.AddInt32(&p.calls, 1)
	cur := atomic.AddInt32(&p.inflight, 1)
	for {
		old := atomic.LoadInt32(&p.maxSeen)
		if cur <= old || atomic.CompareAndSwapInt32(&p.maxSeen, old, cur) {
			break
		}
	}
	defer atomic.AddInt32(&p.inflight, -1)

	var prompt strings.Builder
	for _, m := range req.Messages {
		for _, part := range m.Content {
			prompt.WriteString(part.Text)
		}
	}
	var d time.Duration
	if p.delayFor != nil {
		d = p.delayFor(prompt.String())
	}
	if d > 0 {
		select {
		case <-time.After(d):
		case <-ctx.Done():
			// The per-block deadline fired: surface the ctx error exactly like a
			// real transport would.
			return llm.Message{}, "", llm.Usage{}, ctx.Err()
		}
	}
	return llm.Message{Content: []llm.ContentBlock{{Type: llm.BlockText, Text: "digest body"}}}, "end_turn", llm.Usage{}, nil
}

// f212NewTask builds a task + exploration + compactor, returning the store.
func f212NewTask(t *testing.T, tag string) (*db.ExplorationStore, *db.DB) {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		f178DBUnavailable(t, err)
	}
	d, err := db.Open(dsn)
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _ = d.Close() })
	task, err := d.CreateTaskWithOptions("f212 "+tag, "f212 "+tag, db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	return d.Exploration(task.ExplorationID), d
}

// f212ColdBlocks creates n independent cold pairs and returns their blocks.
// Each pair is a settled intent with two yielded facts, so every pair is a
// self-contained ≥K block that shares no edge with the others.
func f212ColdBlocks(t *testing.T, ts *db.ExplorationStore, n int) ([]block, *coldGraph, map[int64]*db.Node, map[int64]int, map[int64]bool) {
	t.Helper()
	var blocks []block
	for i := 0; i < n; i++ {
		tag := string(rune('A' + i))
		intent, facts := mkColdPair(t, ts, tag)
		blocks = append(blocks, block{Members: []int64{facts[0], facts[1]}, Anchors: []int64{intent}})
	}
	g, nodeByID, err := loadColdGraph(ts)
	if err != nil {
		t.Fatal(err)
	}
	cvers, err := ts.ContentVersions()
	if err != nil {
		t.Fatal(err)
	}
	hot := g.hotSet()
	for _, b := range blocks {
		for _, m := range b.Members {
			if hot[m] {
				t.Fatalf("precondition: member %d must be cold, got hot", m)
			}
		}
	}
	return blocks, g, nodeByID, cvers, hot
}

// TestF212PerBlockTimeoutSkipsSlowBlockAndFoldsTheRest is the ① red/green.
//
// RED (blockTimeout=0, one shared budget): the slow block runs unbounded and the
// round is abandoned when the round ctx dies — nothing is folded.
// GREEN (blockTimeout small): the slow block is cut off at its own deadline, is
// skipped, and the remaining blocks still produce digests.
func TestF212PerBlockTimeoutSkipsSlowBlockAndFoldsTheRest(t *testing.T) {
	// --- RED: no per-block cap, round budget expires during the slow block.
	t.Run("red_no_per_block_timeout", func(t *testing.T) {
		ts, _ := f212NewTask(t, "f212-red")
		blocks, g, nodeByID, cvers, hot := f212ColdBlocks(t, ts, 3)

		slow := blocks[0].Members[0]
		prov := &f212Provider{delayFor: func(p string) time.Duration {
			if strings.Contains(p, "#"+strconv.FormatInt(slow, 10)) {
				return 3 * time.Second // "the 299s block", compressed for the test
			}
			return 0
		}}
		c := NewCompactor(prov, "test-model")
		c.blockConc = 1
		c.blockTimeout = 0 // pre-F212: only the round budget bounds a block

		ctx, cancel := context.WithTimeout(context.Background(), 400*time.Millisecond)
		defer cancel()
		c.foldBlocksParallel(ctx, ts, g, blocks, nodeByID, cvers,
			func(b block) int { return 1 }, hot)

		covered, err := ts.CoveredMembers()
		if err != nil {
			t.Fatal(err)
		}
		// RED precondition (restated by F219/R206). What this subtest pins is that
		// the SLOW block is not folded when only the shared round budget bounds it —
		// blockTimeout=0 must starve that block. It must NOT also pin "nothing at all
		// gets folded": with the phased parallel path the FAST blocks' bodies are
		// already complete and billed by the time the slow block eats the budget, and
		// Phase 3 committing them is F219's fix, not a regression. Asserting the
		// blanket "0 members" made this test lock in the F219 defect itself.
		for _, m := range blocks[0].Members {
			if _, ok := covered[m]; ok {
				t.Fatalf("RED precondition failed: slow-block member %d got covered although the round budget died on it (blockTimeout=0 should starve that block)", m)
			}
		}
	})

	// --- GREEN: per-block cap cuts the slow block, the rest still folds.
	t.Run("green_per_block_timeout_folds_the_rest", func(t *testing.T) {
		ts, _ := f212NewTask(t, "f212-green")
		blocks, g, nodeByID, cvers, hot := f212ColdBlocks(t, ts, 3)

		slow := blocks[0].Members[0]
		prov := &f212Provider{delayFor: func(p string) time.Duration {
			if strings.Contains(p, "#"+strconv.FormatInt(slow, 10)) {
				return 3 * time.Second
			}
			return 0
		}}
		c := NewCompactor(prov, "test-model")
		c.blockConc = 1
		c.blockTimeout = 120 * time.Millisecond // the per-block cap under test

		// The ROUND budget is generous: only the per-block cap can save the round,
		// so a pass cannot be explained by the round deadline.
		ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
		defer cancel()
		c.foldBlocksParallel(ctx, ts, g, blocks, nodeByID, cvers,
			func(b block) int { return 1 }, hot)

		covered, err := ts.CoveredMembers()
		if err != nil {
			t.Fatal(err)
		}
		// The slow block's members must NOT be covered (bounded + skipped)...
		for _, m := range blocks[0].Members {
			if _, ok := covered[m]; ok {
				t.Fatalf("slow block member %d was folded despite exceeding the per-block cap", m)
			}
		}
		// ...and the other two blocks MUST be folded (the round survived).
		for i := 1; i < len(blocks); i++ {
			for _, m := range blocks[i].Members {
				if _, ok := covered[m]; !ok {
					t.Fatalf("block %d member %d NOT folded: one slow block still starved the round", i, m)
				}
			}
		}
		// A slow block must NOT be poisoned: it is transient, so it must be
		// retried next round rather than locked out for poisonedBlockTTL.
		c.mu.Lock()
		npoison := len(c.poisoned)
		c.mu.Unlock()
		if npoison != 0 {
			t.Fatalf("a per-block TIMEOUT was poisoned (%d entries); a slow block is transient and must be retried next round", npoison)
		}
	})
}

// TestF212ParallelCompressionOverlapsAndMatchesSerial is the ② red/green.
//
// RED: blockConc=1 → the wall clock is ~N×latency and max in-flight is 1.
// GREEN: blockConc=N → wall clock collapses and in-flight reaches N, while the
// set of produced digests is identical to the serial run.
func TestF212ParallelCompressionOverlapsAndMatchesSerial(t *testing.T) {
	const n = 3
	const perBlock = 300 * time.Millisecond

	run := func(t *testing.T, conc int) (time.Duration, int32, []string) {
		t.Helper()
		ts, _ := f212NewTask(t, "f212-par-"+strconv.Itoa(conc))
		blocks, g, nodeByID, cvers, hot := f212ColdBlocks(t, ts, n)
		prov := &f212Provider{delayFor: func(string) time.Duration { return perBlock }}
		c := NewCompactor(prov, "test-model")
		c.blockConc = conc
		c.blockTimeout = 30 * time.Second // irrelevant here; do not let it fire

		start := time.Now()
		ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
		defer cancel()
		c.foldBlocksParallel(ctx, ts, g, blocks, nodeByID, cvers,
			func(b block) int { return 1 }, hot)
		elapsed := time.Since(start)

		digests, err := ts.ActiveDigests()
		if err != nil {
			t.Fatal(err)
		}
		// Structural fingerprint: node ids differ between the two runs (each run
		// builds its own task), so signatures cannot be compared literally. What
		// must match is the SHAPE of the work: one digest per block, each covering
		// the same number of members with the same body text and anchor count.
		fp := make([]string, 0, len(digests))
		for _, d := range digests {
			var p struct {
				Body      string `json:"body"`
				MemberIDs struct {
					Facts   []int64 `json:"facts"`
					Intents []int64 `json:"intents"`
				} `json:"member_ids"`
				AnchorIDs []int64 `json:"anchor_ids"`
			}
			if err := json.Unmarshal(d.Payload, &p); err != nil {
				t.Fatal(err)
			}
			fp = append(fp, fmt.Sprintf("%s|%d|%d", p.Body, len(p.MemberIDs.Facts)+len(p.MemberIDs.Intents), len(p.AnchorIDs)))
		}
		sort.Strings(fp)
		return elapsed, atomic.LoadInt32(&prov.maxSeen), fp
	}

	serialElapsed, serialConc, serialFP := run(t, 1)
	parElapsed, parConc, parFP := run(t, n)

	// RED evidence, asserted so a regression back to serial is visible.
	if serialConc != 1 {
		t.Fatalf("serial run reached %d concurrent calls, want 1", serialConc)
	}
	if serialElapsed < n*perBlock {
		t.Fatalf("serial run finished in %v, expected >= %v (N×latency floor)", serialElapsed, n*perBlock)
	}
	// GREEN: real overlap.
	if parConc < 2 {
		t.Fatalf("parallel run reached only %d concurrent calls, want >= 2", parConc)
	}
	// GREEN: throughput. Generous bound so a slow CI box does not flake, while
	// still failing if the blocks were effectively serialised.
	if parElapsed >= serialElapsed {
		t.Fatalf("parallel %v is not faster than serial %v", parElapsed, serialElapsed)
	}
	// Correctness: the folded work is structurally identical regardless of
	// execution order — same digest count, same member/anchor shape, same bodies.
	if len(parFP) != len(serialFP) {
		t.Fatalf("parallel produced %d digests, serial produced %d", len(parFP), len(serialFP))
	}
	for i := range serialFP {
		if serialFP[i] != parFP[i] {
			t.Fatalf("digest %d differs: serial %q vs parallel %q", i, serialFP[i], parFP[i])
		}
	}
	if len(parFP) != n {
		t.Fatalf("expected %d digests (one per block), got %d", n, len(parFP))
	}
}

// TestF212BlockTimeoutEnvDefaults pins the resolution rules: default when unset,
// explicit 0 disables, invalid falls back, negatives are rejected.
func TestF212BlockTimeoutEnvDefaults(t *testing.T) {
	cases := []struct {
		raw  string
		set  bool
		want time.Duration
	}{
		{"", false, defaultCompactionBlockTimeout},
		{"45s", true, 45 * time.Second},
		{"0", true, 0}, // explicit opt-out
		{"nonsense", true, defaultCompactionBlockTimeout},
		{"-5s", true, defaultCompactionBlockTimeout},
	}
	for _, tc := range cases {
		if tc.set {
			t.Setenv(compactionBlockTimeoutEnv, tc.raw)
		}
		if got := compactionBlockTimeout(); got != tc.want {
			t.Fatalf("%s=%q (set=%v): got %v, want %v", compactionBlockTimeoutEnv, tc.raw, tc.set, got, tc.want)
		}
	}
	if defaultCompactionBlockTimeout <= 82*time.Second {
		t.Fatalf("default per-block timeout %v is at/below R191's p90 (82.6s): it would skip the p90 population every round and the cold tail would never drain", defaultCompactionBlockTimeout)
	}
	if defaultCompactionBlockTimeout >= defaultCompactionMaxDur {
		t.Fatalf("default per-block timeout %v must be below the round budget %v, else it never bounds a single block", defaultCompactionBlockTimeout, defaultCompactionMaxDur)
	}
}

// TestF212BlockConcurrencyEnvDefaults pins the concurrency knobs including clamping.
func TestF212BlockConcurrencyEnvDefaults(t *testing.T) {
	cases := []struct {
		raw  string
		set  bool
		want int
	}{
		{"", false, defaultCompactionBlockConcurrency},
		{"4", true, 4},
		{"0", true, 1},
		{"-2", true, 1},
		{"999", true, maxCompactionBlockConcurrency},
		{"abc", true, defaultCompactionBlockConcurrency},
	}
	for _, tc := range cases {
		if tc.set {
			t.Setenv(compactionBlockConcEnv, tc.raw)
		}
		if got := compactionBlockConcurrency(); got != tc.want {
			t.Fatalf("%s=%q (set=%v): got %d, want %d", compactionBlockConcEnv, tc.raw, tc.set, got, tc.want)
		}
	}
}

// TestF212DeadlineIsNotPermanent guards the classification the timeout fix relies
// on: a per-block timeout must never be poisoned, which is only true while a
// deadline error is not classified as a permanent request error.
func TestF212DeadlineIsNotPermanent(t *testing.T) {
	err := context.DeadlineExceeded
	if llm.IsPermanentRequestError(err) {
		t.Fatal("context deadline exceeded is classified PERMANENT: a slow block would be poisoned for 6h instead of retried next round")
	}
	if llm.IsPermanentRequestError(errors.New("context deadline exceeded")) {
		t.Fatal("a wrapped deadline error is classified PERMANENT: a per-block timeout would poison the block")
	}
}
