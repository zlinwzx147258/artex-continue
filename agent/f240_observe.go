package agent

import (
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"
)

// ---------- F248② (R275 P0②): F240 的可判定观测 ----------
//
// WHY THIS EXISTS. R275 proved that the F240 "fix evidence" shipped so far was an
// ATTRIBUTION ERROR. The claim was "F240 → failed 4 变 0". The production rounds
// say otherwise:
//
//	b22 (NO F240)              8 rounds at 5m0.2–5m0.6s   → failed=4 ×8
//	b22 (NO F240) 07:01 起     2m24s / 28s / 56ms / ...   → failed=0 ×6
//	b23 (HAS F240)             18.5s / 49.2s / 2m20s / 50ms → failed=0 ×4
//
// b23 never once touched the 5m round budget, so the TOCTOU window never opened.
// And b22 already reached failed=0 at 2m24s with F240 NOT IN THE BUILD AT ALL.
// "failed=0 是「没跑满预算」的结果，不是「已修好」的证据。"
//
// The defect being fixed is narrow and its evidence is therefore narrow. F240/R268
// is about `sem <- struct{}{}` blocking for up to a whole block's compress time: the
// PRE-send ctx check is stale by the time the slot arrives, so a block would start
// on an already-dead ctx and fail immediately (llm "failed after 0s", latency_ms=0)
// after consuming a slot. The observable consequence is `failed` counting exactly
// blockConc+1 dead blocks in the round TAIL.
//
// Consequently a round only carries ANY information about F240 if the budget was
// actually spent. A round that finished in 50ms says nothing about a race whose
// entire mechanism is "the budget ran out while a block was queued".
//
// TWO INDEPENDENT SIGNALS, deliberately not one:
//
//	① window_opens — the re-check counter (foldBlocksParallel, after `sem <-`,
//	   before `go`): the slot arrived and the ctx was already dead. Every firing is
//	   one real window opening, so window_opens > 0 is PROOF the window opened.
//
//	   F252/R310 CORRECTION: the converse — "when it is 0, the window demonstrably
//	   never opened" — is FALSE, and this file asserted it. window_opens can only
//	   count a window that is reached by the `sem <-` path. Phase 2's loop-top
//	   pre-check breaks out BEFORE `sem <-` once the budget is gone, so a round can
//	   end with zero re-check hits while blocks are still in flight and dying
//	   (production 10:45: window_opens=0 with failed=9). window_opens is therefore
//	   a POSITIVE-ONLY signal: >0 proves an opening, 0 proves nothing. The TOCTOU
//	   signature that does carry evidence is a block STARTING on a dead ctx and
//	   failing in ~0s ("failed after 0s"), which no round here ever logged.
//	② budget split — `fails_in_exhausted` vs `fails_in_partial`, so a failure can
//	   never again be averaged together with a partial round that could not have
//	   produced it.
//
// The headline metric R275 asked for is `fails_in_exhausted_rounds`. It is only
// meaningful alongside `exhausted_rounds`: 0 fails over 0 exhausted rounds is not
// health, it is the absence of a test (exactly the "minSample=20 没打够" mistake
// this batch is meant to stop repeating).
//
// PURE OBSERVATION. No control flow, no gating, no DB writes, no counter read by
// any run. A bug in this file can only lose a log line — it can never change what
// a compaction round does. See the identical constraint in stall/gate.go.
//
// PER EXPLORATION, not process-wide. This is the same error R271 fixed in the F239
// gate (F245): a process-wide accumulator lets one healthy task mask a stalled one.
// Compaction rounds from exp14 must not be able to dilute exp7's exhausted-round
// evidence, so the ledger is keyed by exploration and bounded (LRU) so per-exp
// accumulation cannot become a leak.

const (
	// f240ObserveEnv switches the whole F240 observation off. Observation is on by
	// default: it is pure logging, and the entire point is that the next batch is
	// judged on evidence rather than on an absence of errors.
	f240ObserveEnv = "ARTEX_F240_OBSERVE"
	// f240ExhaustedElapsedEnv overrides the elapsed threshold that classifies a
	// round as budget-exhausted (R275's 290s against the 300s default maxDur).
	f240ExhaustedElapsedEnv = "ARTEX_F240_EXHAUSTED_ELAPSED"
	// f240SummaryIntervalEnv is the wall-clock cadence of the per-exploration
	// summary line. The per-round line is already one line per round; the summary
	// exists so an operator tailing the log sees the CUMULATIVE exhausted-round
	// evidence without grepping the whole batch.
	f240SummaryIntervalEnv = "ARTEX_F240_SUMMARY_INTERVAL"
)

// defaultF240ExhaustedElapsed is 290s, R275's own threshold: 10s of slack under the
// 5m default maxDur. It is deliberately not the exact budget — a round that spent
// 295s of a 300s budget HAS exhausted it, and requiring elapsed >= 300s would miss
// every round where the final commit finished milliseconds early.
const defaultF240ExhaustedElapsed = 290 * time.Second

// defaultF240SummaryInterval is the summary cadence: one line per exploration per
// interval, so a long batch does not bury the decisive counters in per-round noise.
const defaultF240SummaryInterval = 10 * time.Minute

// f240MaxExps bounds the per-exploration ledger. Same reasoning as stall's maxTasks:
// per-exploration accumulation without a bound is a leak in a package whose only
// job is to observe.
const f240MaxExps = 128

// f240ExpStat is one exploration's cumulative round evidence.
type f240ExpStat struct {
	rounds          int // rounds that emitted a summary line (work happened)
	exhaustedRounds int // rounds whose elapsed >= the exhausted threshold
	partialRounds   int // rounds that finished inside the budget
	failsExhausted  int // `failed` blocks summed over EXHAUSTED rounds only
	budgetKilled    int // F252: of failsExhausted, the ones the round budget itself killed
	// F261/R323: the other two causes that used to hide inside "other_fails".
	// Production mis-attributed both to the TOCTOU four times in a row
	// (startup-b25.log 13:41:24 / 13:48:33 / 13:57:30 / 14:06:12). See the
	// roundStats fields and failForAttempt for why neither can be the TOCTOU.
	blockTimedOut    int // F212's own per-block cap fired while the round ctx was ALIVE
	upstreamRejected int // upstream refused the request as permanently unretryable
	failsPartial     int // `failed` blocks summed over partial rounds
	// F386 · otherFailsPrev is the residue (failsExhausted − explained) as of the
	// PREVIOUS round, so the ledger can tell a LIVE regression from a FROZEN historical
	// remainder.
	//
	// Production (R386, task 14, 2026-11-23 00:27–00:49) printed
	//
	//	fail_detail={rounds:47, fails_in_exhausted:350, budget_killed:45, other_fails:305}
	//	fail_detail={rounds:48, fails_in_exhausted:353, budget_killed:48, other_fails:305}
	//	fail_detail={rounds:49, fails_in_exhausted:356, budget_killed:51, other_fails:305}
	//
	// — other_fails FROZEN at 305 across three rounds while budget_killed grew
	// 45→48→51. Every new budget casualty raised failsExhausted by exactly the same
	// amount, so the residue never moved. Yet the WARN arm fires on `otherFails > 0`,
	// i.e. it re-reported the SAME 305 stale failures as a live regression 25 times in
	// six hours. That is the same disease as F380: a sentence asserting something the
	// evidence does not support, and it trains operators to ignore the line.
	//
	// A residue is evidence of a LIVE regression only if it GREW this round. A frozen
	// residue is still worth stating — it means 305 failures were never explained — but
	// as history, not as a signal, and never at WARN.
	otherFailsPrev int
	windowOpens    int       // times the F240 re-check found a dead ctx after a slot
	folded         int       // blocks actually committed, for a throughput trend
	deferred       int       // rounds that stopped early and left work behind
	blockConc      int       // last observed concurrency, so a reader can size the race
	lastEmit       time.Time // summary cadence
	firstExhausted time.Time // when this exp first spent a budget (zero = never)
	seen           uint64    // ledger observation sequence, for LRU eviction
}

// f240Ledger is the process-level, per-exploration accumulator.
type f240Ledger struct {
	mu      sync.Mutex
	byExp   map[int64]*f240ExpStat
	seq     uint64
	enabled bool
	thresh  time.Duration
	every   time.Duration
}

// f240Default is the single ledger used by the compaction round path. Built once so
// the env knobs are read once per process, matching every other compaction knob.
var f240Default = newF240Ledger()

func newF240Ledger() *f240Ledger {
	return &f240Ledger{
		byExp:   map[int64]*f240ExpStat{},
		enabled: f240ObserveEnabled(),
		thresh:  f240ExhaustedElapsed(),
		every:   f240SummaryInterval(),
	}
}

func f240ObserveEnabled() bool {
	raw := strings.TrimSpace(os.Getenv(f240ObserveEnv))
	if raw == "" {
		return true // default ON: pure logging, and the absence of it is what R275 rejected
	}
	switch strings.ToLower(raw) {
	case "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

func f240ExhaustedElapsed() time.Duration {
	raw := strings.TrimSpace(os.Getenv(f240ExhaustedElapsedEnv))
	if raw == "" {
		return defaultF240ExhaustedElapsed
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.Printf("[compaction][f240] ignore invalid %s=%q — using default %v",
			f240ExhaustedElapsedEnv, raw, defaultF240ExhaustedElapsed)
		return defaultF240ExhaustedElapsed
	}
	return d
}

func f240SummaryInterval() time.Duration {
	raw := strings.TrimSpace(os.Getenv(f240SummaryIntervalEnv))
	if raw == "" {
		return defaultF240SummaryInterval
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.Printf("[compaction][f240] ignore invalid %s=%q — using default %v",
			f240SummaryIntervalEnv, raw, defaultF240SummaryInterval)
		return defaultF240SummaryInterval
	}
	return d
}

// f240Round is the immutable snapshot of one finished round handed to the ledger.
type f240Round struct {
	expID      int64
	mode       string
	folded     int
	failed     int
	skipped    int
	deferred   bool
	blockConc  int
	windowOpen int
	// budgetKilled (F252) is the subset of `failed` that died because the round
	// budget was already gone — see roundStats.budgetKilled. In a budget-exhausted
	// round these are the EXPECTED in-flight casualties, so they must not be
	// reported as evidence that F240's TOCTOU fix failed.
	budgetKilled int
	// F261/R323: the two other known causes, so `other_fails` can finally mean
	// "no known cause applies" instead of "everything except the budget".
	blockTimedOut    int
	upstreamRejected int
	elapsed          time.Duration
}

// record folds one finished round into the ledger and returns the fields the round
// line should carry plus whatever cumulative summary is due.
//
// It returns (detail, warn) where detail is the always-printed per-round fail_detail
// string and warn is non-empty when the cumulative evidence says the F240 defect is
// LIVE. Both are pure formatting decisions taken from counters; nothing here is read
// back by any compaction path.
func (l *f240Ledger) record(r f240Round) (budget string, failsInExhausted int, detail string, summary string, warn string) {
	if l == nil || !l.enabled {
		return "", 0, "", "", ""
	}
	exhausted := r.elapsed >= l.thresh

	l.mu.Lock()
	l.seq++
	st := l.byExp[r.expID]
	if st == nil {
		if len(l.byExp) >= f240MaxExps {
			l.evictLocked()
		}
		st = &f240ExpStat{}
		l.byExp[r.expID] = st
	}
	st.seen = l.seq
	st.rounds++
	st.folded += r.folded
	if r.deferred {
		st.deferred++
	}
	st.windowOpens += r.windowOpen
	if r.blockConc > 0 {
		st.blockConc = r.blockConc
	}
	if exhausted {
		st.exhaustedRounds++
		st.failsExhausted += r.failed
		st.budgetKilled += r.budgetKilled
		st.blockTimedOut += r.blockTimedOut
		st.upstreamRejected += r.upstreamRejected
		if st.firstExhausted.IsZero() {
			st.firstExhausted = time.Now()
		}
	} else {
		st.partialRounds++
		st.failsPartial += r.failed
	}

	if exhausted {
		budget = "exhausted"
		failsInExhausted = r.failed
	} else {
		budget = "partial"
		failsInExhausted = -1 // distinct from 0: a partial round cannot testify about F240
	}

	// F287/R349: the residue is computed ONCE, here, and both consumers (the
	// fail_detail line and the WARN decision below) read this same value. Before
	// F287 each recomputed `failsExhausted - kills - timeout - rejected` inline,
	// which is how a NEGATIVE residue could reach `default:` unnoticed: the three
	// `case otherFails > 0` arms never fire on a negative, so a round whose parts
	// summed to MORE than its total was reported as "非回归：全部有明确归因".
	// A negative residue is not "no evidence of a regression" — it is evidence
	// that the accounting itself is broken (double counting), and it must be said.
	explainedKnown := st.budgetKilled + st.blockTimedOut + st.upstreamRejected
	otherFails := st.failsExhausted - explainedKnown
	// F386 · how much the residue GREW this round. A residue that did not move is not
	// evidence that the defect is alive now — it is the same stale number being
	// re-reported. See the otherFailsPrev field for the production triple that proves
	// the distinction matters (other_fails frozen at 305 while budget_killed grew).
	otherFailsDelta := otherFails - st.otherFailsPrev
	st.otherFailsPrev = otherFails

	// F261/R323: every bucket is printed, not just the budget, so a reader can
	// verify the attribution instead of trusting the verdict. other_fails is
	// defined here as the RESIDUE after all three known causes.
	detail = fmt.Sprintf("fail_detail={rounds:%d, exhausted_rounds:%d, fails_in_exhausted:%d, budget_killed:%d, block_timeout:%d, upstream_rejected:%d, other_fails:%d, partial_rounds:%d, fails_in_partial:%d, window_opens:%d}",
		st.rounds, st.exhaustedRounds, st.failsExhausted, st.budgetKilled, st.blockTimedOut, st.upstreamRejected,
		otherFails,
		st.partialRounds, st.failsPartial, st.windowOpens)
	if otherFails < 0 {
		// Print the contradiction on the always-emitted line too, so a reader who
		// only greps fail_detail cannot mistake -2 for "3 explained of 10".
		detail += fmt.Sprintf(" ⚠ other_fails<0：归因分项之和 %d > 总数 %d（重复计数，归因失效）",
			explainedKnown, st.failsExhausted)
	}

	// WARN only on evidence that the defect is ALIVE, never on the absence of it.
	// Two distinct shapes, because they call for different follow-ups:
	//   · fails_in_exhausted > 0      → the race still burns blocks (regression);
	//   · window_opens > 0 && failed  → the window opened and blocks died in it.
	// A high window_opens with 0 fails is NOT a warning: that is the fix working
	// (the slot was released instead of starting a doomed call).
	// F252/R310: the FIRST arm used to fire on any failsExhausted > 0 and assert
	// "F240's TOCTOU 仍在白烧块". That attribution was WRONG, and production proved
	// it: the 10:45 round reported failed=9 with window_opens=0, and all nine corpse
	// lines were `deadline reached` for blocks that were ALREADY compressing (their
	// llm lines read "attempt 3/21 failed after 10.3–21.9s", i.e. no block ever
	// STARTED on a dead ctx). The nine are the blockConc in-flight casualties of the
	// round budget ending, plus three that hit F212's own 2m per-block cap. So the
	// arm now fires on failsExhausted-budgetKilled > 0, i.e. only on failures the
	// budget does NOT explain, and it says what it actually knows.
	// F261/R323: SUBTRACT EVERY KNOWN CAUSE, not just the budget.
	//
	// F252 fixed one attribution error (budget casualties read as TOCTOU) and
	// introduced the next one: `otherFails` was failsExhausted-budgetKilled, so
	// every failure whose cause was NOT the round budget fell straight into
	// "这才是 F240 的 TOCTOU 嫌疑". Production then emitted that sentence EIGHT
	// times for one exploration, and the log's own neighbouring lines refute it:
	//
	//	13:40:42 [compaction] block timeout exp=14 ... (per-block cap 2m0s)
	//	13:41:13 [compaction] PERMANENT-FAILURE exp=14 ... status 403
	//	13:41:24 [compaction][f240][WARN] ... other_fails=4 —— F240 的 TOCTOU 嫌疑
	//
	// Neither of those two can be a TOCTOU. The block timeout REQUIRES the round
	// ctx to be alive (F212 skips one block and continues the round); the permanent
	// rejection is a verdict about the request bytes. The TOCTOU's only signature is
	// a block STARTING on a dead ctx and dying in ~0s — `grep -c "failed after 0s"`
	// over the same production log = 0. So classify all three causes and subtract them.
	//
	// The residue is NOT automatically a TOCTOU either: it is "no known cause
	// applies", and that is all this line is allowed to claim.
	// (otherFails / explainedKnown are computed once above, next to the
	// fail_detail line — F287: one definition, two readers, no drift.)
	switch {
	case otherFails < 0 && otherFailsDelta < 0:
		// F287/R349: THIS ARM MUST BE FIRST for a negative residue, which means the
		// buckets sum to more than the total they are supposed to partition (double
		// counting), so every `otherFails > 0` arm below is arithmetically dead and
		// the switch would land on `case st.failsExhausted > 0` — the
		// "非回归：全部有明确归因 / 未解释=0" sentence. That is the defect R349
		// named: 矛盾被报告为健康. F252 fixed an attribution error and F261 fixed
		// another; this residue is the third instance of the same shape, so the
		// negative is now a first-class verdict instead of falling through.
		//
		// It is NOT a TOCTOU claim and must not be phrased as one: the counters
		// disagree, so this ledger cannot say anything about which failures were
		// real. What it CAN say is that the accounting is broken and by how much.
		//
		// R386 P2-3 · the growth test is what makes this consistent with the frozen-
		// residue arm below: a double-counting bug being CORRECTED (delta > 0, moving
		// toward zero) is not a fresh alarm — the accounting is healing. Only a
		// WORSENING contradiction is news. Without this, a converging count re-fires
		// the same alarm every round, which is the very defect F386 exists to remove.
		warn = fmt.Sprintf("观测异常（非 TOCTOU 结论）：归因分项之和 %d 超过失败总数 %d —— 存在重复计数，fails_in_exhausted=%d = 预算杀死 %d + 块超时 %d + 上游拒绝 %d，负残留 %d（本轮恶化 %d）。三个分项本应是 failed 的互斥子集，此形态下本台账的归因不可用，请检查 failForAttempt 的分类是否被重复计入（对照 rounds=%d exhausted_rounds=%d 与各轮 fail_detail）",
			explainedKnown, st.failsExhausted, st.failsExhausted,
			st.budgetKilled, st.blockTimedOut, st.upstreamRejected, otherFails, -otherFailsDelta,
			st.rounds, st.exhaustedRounds)
	case otherFails < 0:
		// R386 P2-3 · negative residue that is CONVERGING (delta > 0, toward zero).
		// The double-counting is still there — it must stay visible — but it is not
		// news, so it does not get the alarm. Same rule as the frozen >0 arm below.
		//
		// R389 P2-1 · no `_ = otherFailsDelta` here. It was dead code: the arm's
		// guard already mentions the variable, so Go considers it used, and the value
		// is not needed to render anything. (The previous batch deleted the identical
		// no-op from the frozen >0 arm; adding it back here would have been the same
		// mistake in the other branch.)
	case otherFails > 0 && otherFailsDelta > 0 && st.windowOpens > 0:
		// The ONE shape that carries LIVE TOCTOU evidence: a known window opened (the
		// re-check fired: a slot arrived on a dead ctx) AND the residue GREW this round.
		// F386: the growth test is what makes this a signal instead of a stuck counter.
		// Still stated as a suspicion, with every bucket named so the reader can check
		// the arithmetic instead of trusting the verdict.
		warn = fmt.Sprintf("回归信号（TOCTOU 嫌疑）：本轮新增 %d 个无法归因的失败（累计未解释 %d；fails_in_exhausted=%d = 预算杀死 %d + 块超时 %d + 上游拒绝 %d），且 window_opens=%d>0（复检确曾命中死 ctx）—— 请核对这几轮的 \"failed after 0s\"/latency_ms=0 是否出现",
			otherFailsDelta, otherFails, st.failsExhausted, st.budgetKilled, st.blockTimedOut, st.upstreamRejected, st.windowOpens)
	case otherFails > 0 && otherFailsDelta > 0:
		// Unexplained failures that GREW, WITHOUT a window opening. R310's core lesson
		// applies: window_opens=0 is not proof no window opened, but it IS proof this
		// line cannot claim one did. Say "needs a human", never "TOCTOU 嫌疑".
		warn = fmt.Sprintf("需人工复核：本轮新增 %d 个无法归因的失败（累计未解释 %d；fails_in_exhausted=%d = 预算杀死 %d + 块超时 %d + 上游拒绝 %d），但 window_opens=0 —— 复检未命中，无法据此归因为 F240 的 TOCTOU；未解释的失败也可能是 F228 截断类错误（本台账不分类）",
			otherFailsDelta, otherFails, st.failsExhausted, st.budgetKilled, st.blockTimedOut, st.upstreamRejected)
	case otherFails > 0:
		// F386 · FROZEN residue: other_fails is non-zero but did not grow this round.
		// This is history, not a live signal — the failures happened in an earlier round
		// and no new ones joined them. Reporting it at WARN is what made production emit
		// the same 305-failure alarm 25 times in six hours, training operators to ignore
		// the line (same disease as F380).
		//
		// Deliberately NOT warn: the per-round fail_detail line already carries
		// other_fails=<n>, so the number stays visible on every round — what changes is
		// that it is no longer dressed up as a live alarm. Suppressing it entirely would
		// be the opposite defect (a real 305-failure backlog going silent).
	case st.failsExhausted > 0:
		// Everything is attributed. Name the causes so the operator sees WHY this is
		// not a regression — and note that a genuine TOCTOU signature in such a round
		// cannot exist, because it would have landed in the residue above.
		warn = fmt.Sprintf("非回归：budget-exhausted 轮次里 failed=%d 全部有明确归因（预算杀死=%d, 块超时=%d [F212 的 2m 单块上限, 意味着轮次 ctx 当时还活着], 上游永久拒绝=%d），未解释=0 —— 均非 F240 的 TOCTOU 形态",
			st.failsExhausted, st.budgetKilled, st.blockTimedOut, st.upstreamRejected)
	case st.windowOpens > 0 && st.failsPartial+st.failsExhausted > 0:
		warn = fmt.Sprintf("窗口打开且伴随失败：window_opens=%d 次（每次=拿到槽时 ctx 已死），累计 failed=%d（预算杀死 %d, 块超时 %d, 上游拒绝 %d, 未解释 %d）—— 复检生效但仍有块死在窗口外",
			st.windowOpens, st.failsPartial+st.failsExhausted, st.budgetKilled, st.blockTimedOut, st.upstreamRejected,
			st.failsPartial+st.failsExhausted-explainedKnown)
	}

	now := time.Now()
	// every <= 0 means "emit on every round". Only a test / an explicit diagnostic
	// sets it that way (the env parser rejects non-positive values), and it exists
	// because Windows' ~15ms clock granularity makes a tiny positive interval fire
	// unpredictably — a cadence bug in the TEST, not in the observation.
	due := l.every <= 0 || now.Sub(st.lastEmit) >= l.every
	suppressed := st.exhaustedRounds == 0 && st.rounds >= 8
	if due {
		st.lastEmit = now
		summary = fmt.Sprintf("轮次台账 exp=%d：rounds=%d exhausted_rounds=%d fails_in_exhausted=%d budget_killed=%d block_timeout=%d upstream_rejected=%d other_fails=%d partial_rounds=%d fails_in_partial=%d window_opens=%d folded=%d deferred=%d blockConc=%d 门槛=%v",
			r.expID, st.rounds, st.exhaustedRounds, st.failsExhausted, st.budgetKilled, st.blockTimedOut, st.upstreamRejected,
			otherFails,
			st.partialRounds, st.failsPartial,
			st.windowOpens, st.folded, st.deferred, st.blockConc, l.thresh)
		if otherFails < 0 {
			// The cadence line is the one an operator reads first; if it printed the
			// bare negative (-2) next to other_fails, that reads as "a small residue"
			// rather than "the buckets overlap". Name it here as well.
			//
			// R389 P2-2 · but do NOT dress it as a fresh alarm when it is not one.
			// The WARN decision above already learned this (only a WORSENING residue
			// is news); the cadence line printed the ⚠️ on every emission for a
			// residue that had stopped moving, i.e. the same "history read as live
			// regression" defect F386 exists to remove, one layer up. State the
			// number factually and reserve the warning for an actual worsening.
			if otherFailsDelta < 0 {
				summary += fmt.Sprintf(" —— ⚠️ 观测异常：归因分项之和 %d > fails_in_exhausted %d（负残留 %d，本轮恶化 %d）",
					explainedKnown, st.failsExhausted, otherFails, -otherFailsDelta)
			} else {
				summary += fmt.Sprintf(" —— 归因分项之和 %d > fails_in_exhausted %d（负残留 %d，本轮未恶化；重复计数仍在，详见 fail_detail）",
					explainedKnown, st.failsExhausted, otherFails)
			}
		}
		// Only say the negative out loud when it is actually informative: after
		// enough rounds with ZERO exhausted ones, "failed=0" cannot be evidence,
		// and this line is what stops the next round of mis-attribution.
		if suppressed {
			summary += " —— ⚠️ 至今 0 个跑满预算的轮次：任何 failed=0 都【不是】F240 的证据（见 R275）"
		}
	}
	l.mu.Unlock()
	return budget, failsInExhausted, detail, summary, warn
}

// evictLocked drops the least-recently-observed exploration. LRO rather than FIFO:
// an actively compacting exploration was just touched, so it is never the oldest.
func (l *f240Ledger) evictLocked() {
	var oldest int64
	var min uint64 = ^uint64(0)
	first := true
	for id, st := range l.byExp {
		if first || st.seen < min {
			oldest, min, first = id, st.seen, false
		}
	}
	if !first {
		delete(l.byExp, oldest)
	}
}

// f240Snapshot returns one exploration's cumulative evidence (for tests / a future
// metrics endpoint). Reporting only — nothing in the compaction path reads it.
func (l *f240Ledger) snapshot(expID int64) (f240ExpStat, bool) {
	if l == nil {
		return f240ExpStat{}, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	st, ok := l.byExp[expID]
	if !ok {
		return f240ExpStat{}, false
	}
	return *st, true
}
