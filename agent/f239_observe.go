package agent

import (
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"

	"github.com/Autumn-27/artex/stall"
	"github.com/Autumn-27/norma/harness"
)

// ---------- F248② (R275 P0②): F239 的可判定观测 ----------
//
// WHY THIS EXISTS. The F239 health claim was "findings=0 → 修好了". R277 then
// measured the thing that claim could not: report_finding was called ZERO times
// after 00:47:16, and across ALL "tool execution interrupted" events it accounts
// for 6, against record_fact 755. "A writeback that is never CALLED is not a
// writeback that was REFUSED." The finding was never thought of.
//
// That is the universe this ledger has to separate, and `findings=0` collapses all
// three hypotheses into one indistinguishable number:
//
//	(a) 修好了，确实没漏洞          → 收尾跑了，模型判定为无（合法的 0）
//	(b) 修了但模型从未尝试上报      → 收尾跑了，report_finding 调用 0 次
//	(c) 根本没跑（无 intent 完成）  → 收尾次数为 0
//
// Today only (c) is visible, and only by accident (an empty log). The decisive
// split is between "ran and never attempted" and "ran and the attempt was
// rejected": the first is a prompt/model problem, the second is a tool problem,
// and they need opposite fixes.
//
// WHAT IS MEASURED, per exploration (not process-wide — the F245/R271 lesson: one
// healthy task must not be able to mask a stalled one):
//
//	settlement_total               runs that entered the wrap-up phase
//	settlement_no_finding_attempt  …of which report_finding was never called  ← (b)
//	settlement_finding_rejected    …of which it was called and every call failed
//	findings_created               findings that actually landed
//	intents_completed              the R266 denominator
//	findings_per_100_intents       vs the MEASURED baseline (see F250 below)
//
// ---------- F250 (R296): the 4.17 comparison was fiction ----------
//
// This ledger printed "findings_per_100_intents=… (R266 基线 4.17)". R296 re-measured
// production: for task 14 over the last 7 days it is 38 findings / 2217 intents =
// 1.71 per 100, and that same task's daily value ranges 0.00 … 4.17 … 16.67. A
// constant was being printed as if it were the system's own rate, so every line
// invited an operator to conclude "we are below baseline" when the baseline itself
// was contaminated (pooled across tasks, measured in a retired task mix).
//
// The fix is to stop comparing to a stored number and print the MEASURED one, with
// its provenance, so the line can be read without knowing R266:
//	findings_per_100_intents=<own ratio> vs 实测基线=<measured>/100
// When no baseline has been measured (no DB, or a fresh process), the line says
// 实测基线=未测量 instead of substituting a constant. A number an operator cannot
// attribute is worse than no number — that is the R296 lesson, not a style choice.

// ⚠️ HONESTY CONSTRAINTS — three things this OBSERVER cannot establish, stated here
// rather than papered over, because over-claiming a cause is exactly the R275 error
// this file exists to prevent.
//
//  1. The settlement BOUNDARY is not observable from the event stream. harness injects
//     the wrap-up prompt as a user message, which produces no Event; `settling` is a
//     field on the private loop. Attributing a call to "the settlement phase" would
//     therefore require editing harness/query.go, which is owned by the F243/F244 work
//     in this same batch. So the counters below are counted over the WHOLE run and
//     attributed to the run whose reason is a budget hit — i.e. they are an UPPER
//     BOUND on settlement-phase attempts, never an understatement. That is the safe
//     direction: "no attempt anywhere in this exhausted run" is a strictly stronger
//     statement than "no attempt during its wrap-up", so `settlement_no_finding_attempt`
//     is sound; only the phase-exact count is stronger than what is claimed.
//
//  2. WHY a model did not attempt is NOT observable. A model that judged "no
//     vulnerability here" and a model that never considered the question produce the
//     IDENTICAL trace. This ledger therefore reports `settlement_no_finding_attempt`
//     as a COUNT, never as a verdict, and never asserts the model "forgot" — that
//     would repeat R275's error in the other direction. The count still answers the
//     batch-level question it was built for: if the window is widened (F241) and the
//     count stays equal to settlement_total, the extra time bought no attempt.
//
//  3. `intents_completed` counts runs that reached a Terminal with a worker session ID,
//     which is R266's own "completed" definition (terminal intents, 7459 of them), not
//     a DB count of rows in state 'done'. A run cut by pause/kill still reaches a
//     Terminal and is counted; that matches R266's denominator, which deliberately
//     included every terminal outcome.
//
// PURE OBSERVATION. No control flow, no gating, no DB writes, no counter read back by
// any run. A bug here can only lose a log line.

const (
	// f239ObserveEnv switches the settlement ledger off. On by default for the same
	// reason as its F240 twin: an absence of errors is not evidence of health.
	f239ObserveEnv = "ARTEX_F239_OBSERVE"
	// f239SummaryIntervalEnv is the wall-clock cadence of the cumulative line.
	f239SummaryIntervalEnv = "ARTEX_F239_SUMMARY_INTERVAL"
)

// defaultF239SummaryInterval: one cumulative line per 10 minutes. The per-run line is
// already bounded by the worker run rate, so the summary exists only to make the
// RATIO visible without grepping a whole batch.
const defaultF239SummaryInterval = 10 * time.Minute

// f239MaxWindows bounds the per-exploration table (same reasoning as f240MaxExps).
const f239MaxWindows = 128

// reportFindingTool is the single tool this ledger watches, named once so the
// prompt-side name (wrapupWritebackToolsByAgent) and the observation-side name cannot
// drift apart silently.
const reportFindingTool = "report_finding"

// f239Window is one exploration's cumulative settlement evidence. Counters are split
// by OUTCOME rather than kept as one "findings" number precisely because the whole
// defect is that a single number cannot distinguish the three states.
type f239Window struct {
	runs          int // terminal worker runs observed (R266 denominator)
	budgetHits    int // subset whose reason was a budget hit ⇒ entered wrap-up
	noAttempt     int // budget hits where report_finding was never called
	called        int // budget hits where it WAS called at least once
	rejected      int // …of which nothing landed and at least one call errored
	created       int // findings that landed (all runs)
	otherRejected int // non-finding write-back failures, for the F241 context
	lastEmit      time.Time
	seen          uint64
}

// FindingsPer100 is THIS window's own churn ratio. It is no longer compared to a
// stored constant (F250/R296: the stored 4.17 was contaminated and did not describe
// any single task); the summary line prints it next to the measured baseline so the
// two are visible side by side and an operator can judge the difference himself.
func (w f239Window) FindingsPer100() float64 {
	if w.runs == 0 {
		return 0
	}
	return float64(w.created) * 100 / float64(w.runs)
}

// NoAttemptRatePct is the share of wrap-up runs that never called report_finding.
// This is the number that answers R269's question ("did the extra window buy an
// attempt?"): a rate that stays high after the window is enlarged means the
// remaining defect is the prompt/model, not the budget.
func (w f239Window) NoAttemptRatePct() float64 {
	if w.budgetHits == 0 {
		return 0
	}
	return float64(w.noAttempt) * 100 / float64(w.budgetHits)
}

// f239Baseline returns the MEASURED reference distribution (F250/R296). ok=false
// means nothing has been measured yet, in which case callers must say so rather
// than fall back to a constant — the constant is what R296 falsified.
//
// It reads the gate's cache instead of querying: the gate already measures this
// quantity once per process and then hourly, and a second independent query here
// would be both duplicate load and a second definition of the same number.
// f239BaselineFn is the seam: tests substitute a measured baseline so both branches
// of the summary line can be pinned without a database.
var f239BaselineFn = stall.CurrentBaseline

func f239Baseline() (stall.Baseline, bool) {
	return f239BaselineFn()
}

// f239Ledger is the process-level, per-exploration accumulator.
type f239Ledger struct {
	mu      sync.Mutex
	byExp   map[int64]*f239Window
	seq     uint64
	enabled bool
	every   time.Duration
}

var f239Default = newF239Ledger()

func newF239Ledger() *f239Ledger {
	return &f239Ledger{
		byExp:   map[int64]*f239Window{},
		enabled: f239ObserveEnabled(),
		every:   f239SummaryInterval(),
	}
}

func f239ObserveEnabled() bool {
	raw := strings.TrimSpace(os.Getenv(f239ObserveEnv))
	if raw == "" {
		return true
	}
	switch strings.ToLower(raw) {
	case "0", "false", "no", "off":
		return false
	default:
		return true
	}
}

func f239SummaryInterval() time.Duration {
	raw := strings.TrimSpace(os.Getenv(f239SummaryIntervalEnv))
	if raw == "" {
		return defaultF239SummaryInterval
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.Printf("[settle][f239] ignore invalid %s=%q — using default %v",
			f239SummaryIntervalEnv, raw, defaultF239SummaryInterval)
		return defaultF239SummaryInterval
	}
	return d
}

// f239Tally is the running observation for ONE run, accumulated while the activity
// stream is consumed and folded in once when the Terminal arrives. Keeping it per-run
// is what preserves the per-run split.
type f239Tally struct {
	findingCall int // report_finding invocations (tool_use side ⇒ attempt, even if refused)
	findingErr  int // of which this many results came back IsError
	created     int // findings that landed
	otherErr    int // non-finding WRITE-BACK failures, context only — see F249 below
}

// f239OtherWritebackTools is the set of graph write-back tools counted as "other"
// (i.e. every write-back EXCEPT report_finding, which has its own counter).
//
// SOURCE OF TRUTH — this is derived, not duplicated, from the very table F243 hands
// to the harness as the wrap-up write-back list (wrapup.go:
// wrapupWritebackToolsByAgent). That is the point: the prompt-side claim "these are
// the mandatory write-backs" and the observation-side counter must not drift apart,
// exactly the reason reportFindingTool is named once at the top of this file.
//
// Initialisation order is guaranteed by the language: a package-level var whose
// initialiser references wrapupWritebackToolsByAgent is initialised after it.
var f239OtherWritebackTools = func() map[string]bool {
	m := map[string]bool{}
	for _, tools := range wrapupWritebackToolsByAgent {
		for _, name := range tools {
			if name != reportFindingTool {
				m[name] = true
			}
		}
	}
	return m
}()

// observeToolUse records an ATTEMPT. Counting on the tool_use side, not the result
// side, is deliberate: an attempt refused before execution ("tool execution
// interrupted") emits a tool_use and an error result, but a tool masked out of the
// schema emits neither — and the difference between "没想到" (no tool_use) and
// "被拒" (tool_use + error result) is exactly the distinction this ledger exists to
// draw. Counting attempts from tool_use and outcomes from the result keeps them
// separable.
func (t *f239Tally) observeToolUse(name string) {
	if t == nil {
		return
	}
	if name == reportFindingTool {
		t.findingCall++
	}
}

// observeToolResult records the OUTCOME of a tool call.
//
// F249 (R296): `other_writeback_errors` counted EVERY non-report_finding tool
// failure — Bash, Write, Edit, TaskStop, TaskOutput, node_detail — so a healthy run
// that merely hit a few shell errors logged `other_writeback_errors=8` and the
// ledger appeared to contradict its own "写回 事实2 资产0 漏洞0". The counter is
// named for WRITE-BACKS, so it must be keyed on the write-back tool set, not on
// "anything that is not report_finding". Whitelist, never blacklist: a name the
// ledger does not positively recognise (including the "" that a result with no
// matching tool_use resolves to) is NOT a write-back and cannot inflate the count.
//
// The error bit is the harness's own `ev.ToolResult.IsError` — a boolean the engine
// sets (tool.Errorf / interrupted / blocked-by-hook). Nothing here ever reads a
// number out of the result text: "写回 事实3" shares no code path with this counter.
func (t *f239Tally) observeToolResult(name string, isErr bool, out string) {
	if t == nil {
		return
	}
	if name != reportFindingTool {
		if isErr && f239OtherWritebackTools[name] {
			t.otherErr++
		}
		return
	}
	if isErr {
		t.findingErr++
		return
	}
	// A successful report_finding result is the ONLY evidence a finding landed. The
	// tool's own returned text is what the model reads, so it is also what is counted
	// here — no DB read, and no inference from a later query that could belong to a
	// different run.
	if strings.Contains(out, "finding recorded") || strings.Contains(out, `"finding_id"`) {
		t.created++
	}
}

// f239Run is the immutable per-run observation handed to the ledger.
type f239Run struct {
	expID    int64
	intentID int64
	reason   harness.TerminalReason
}

// budgetHit reports whether this terminal reason means the run entered the wrap-up
// phase. Only MaxTurns and MaxDuration trigger settlement (harness beginSettlement),
// and both are exactly the reasons the engine maps to `exhausted`. ReasonCompleted is
// deliberately NOT a budget hit: a run that finished on its own never settled, so
// counting it would dilute the settlement population with runs that could not have
// attempted anything.
func budgetHit(r harness.TerminalReason) bool {
	return r == harness.ReasonMaxTurns || r == harness.ReasonTimeout
}

// observeRun folds one finished worker run into the ledger and returns the per-run
// line plus any due cumulative summary and WARN.
func (l *f239Ledger) observeRun(r f239Run, t *f239Tally) (line, summary, warn string) {
	if l == nil || !l.enabled {
		return "", "", ""
	}
	settled := budgetHit(r.reason)

	l.mu.Lock()
	l.seq++
	w := l.byExp[r.expID]
	if w == nil {
		if len(l.byExp) >= f239MaxWindows {
			l.evictLocked()
		}
		w = &f239Window{}
		l.byExp[r.expID] = w
	}
	w.seen = l.seq
	w.runs++
	w.created += t.created
	w.otherRejected += t.otherErr

	if settled {
		w.budgetHits++
		switch {
		case t.findingCall == 0:
			w.noAttempt++
		case t.created > 0:
			w.called++
		case t.findingErr > 0:
			// Called at least once, nothing landed, at least one call errored ⇒ 被拒.
			// A phase that called 3×, failed 2× and succeeded once is a success with
			// retries, not a rejection — the `t.created > 0` case above catches it,
			// because inflating this number would destroy the very distinction it draws.
			w.called++
			w.rejected++
		default:
			// Called, no error, but the success text carried no recorded marker. An
			// attempt with an unconfirmed outcome — never silently promoted to a
			// finding, since the two cannot be told apart from here.
			w.called++
		}
	}

	verdict := "run_completed_no_budget_hit"
	switch {
	case !settled:
		verdict = "run_completed_no_budget_hit"
	case t.created > 0:
		verdict = "finding_created"
	case t.findingCall == 0:
		verdict = "settlement_no_finding_attempt"
	case t.findingErr > 0:
		verdict = "settlement_finding_rejected"
	default:
		verdict = "settlement_finding_attempt_unconfirmed"
	}

	line = fmt.Sprintf("run settle-obs exp=%d intent=%d reason=%v verdict=%s finding_calls=%d finding_errors=%d created=%d other_writeback_errors=%d",
		r.expID, r.intentID, r.reason, verdict, t.findingCall, t.findingErr, t.created, t.otherErr)

	if settled && t.findingCall == 0 {
		warn = fmt.Sprintf("收尾期 report_finding 调用 0 次（exp=%d intent=%d reason=%v）—— 这是【没想到】，不是「被拒」，也不是「预算不足」；窗口放大后若该计数仍等于收尾次数，则瓶颈在提示词/模型而非窗口",
			r.expID, r.intentID, r.reason)
	}
	if settled && t.findingCall > 0 && t.created == 0 && t.findingErr > 0 {
		warn = fmt.Sprintf("report_finding 被拒（exp=%d intent=%d 调用 %d 次、成功 0 次、报错 %d 次）—— 这是【工具/参数】问题，不是「没想到」也不是预算",
			r.expID, r.intentID, t.findingCall, t.findingErr)
	}

	now := time.Now()
	// every <= 0 => emit on every run (tests / explicit diagnostics only; the env
	// parser rejects non-positive values). Windows' ~15ms granularity would
	// otherwise make a tiny positive interval fire unpredictably.
	if l.every <= 0 || now.Sub(w.lastEmit) >= l.every {
		w.lastEmit = now
		// F250: the baseline is MEASURED, never hardcoded, and its provenance is on the
		// line. An unmeasured baseline prints 未测量 rather than a plausible-looking
		// constant — the constant is precisely what R296 falsified.
		base := "未测量"
		if b, ok := f239Baseline(); ok {
			base = fmt.Sprintf("%.2f/100", b.PooledRate)
		}
		summary = fmt.Sprintf("收尾台账 exp=%d：settlement_total=%d settlement_no_finding_attempt=%d settlement_finding_rejected=%d findings_created=%d intents_completed=%d findings_per_100_intents=%.2f vs 实测基线=%s no_attempt_rate=%.1f%% other_writeback_errors=%d",
			r.expID, w.budgetHits, w.noAttempt, w.rejected, w.created, w.runs,
			w.FindingsPer100(), base, w.NoAttemptRatePct(), w.otherRejected)
		if w.budgetHits == 0 && w.runs >= 8 {
			// The (c) shape, said out loud: findings=0 here is not health, it is the
			// absence of the very population that could produce evidence.
			summary += " —— ⚠️ 至今 0 次收尾(无 run 撞预算)：任何 findings=0 都【不是】F239 的证据"
		}
	}
	l.mu.Unlock()
	return line, summary, warn
}

func (l *f239Ledger) evictLocked() {
	var oldest int64
	var min uint64 = ^uint64(0)
	first := true
	for id, w := range l.byExp {
		if first || w.seen < min {
			oldest, min, first = id, w.seen, false
		}
	}
	if !first {
		delete(l.byExp, oldest)
	}
}

// f239Snapshot returns one exploration's cumulative evidence (tests / metrics).
func (l *f239Ledger) snapshot(expID int64) (f239Window, bool) {
	if l == nil {
		return f239Window{}, false
	}
	l.mu.Lock()
	defer l.mu.Unlock()
	w, ok := l.byExp[expID]
	if !ok {
		return f239Window{}, false
	}
	return *w, true
}

// f239ExpFromSessionID extracts the exploration id from a worker session id
// ("exp%d-worker-i%d", see WorkerSessionID) so the ledger can be keyed per
// exploration. Returns (0, false) for any other session (planner, mainagent, chat,
// orchestrator) — this observation is deliberately scoped to WORKER runs, because
// those are the only ones whose settlement carries the finding adjudication.
func f239ExpFromSessionID(sessionID string) (int64, bool) {
	s := strings.TrimPrefix(sessionID, "exp")
	if s == sessionID {
		return 0, false
	}
	dash := strings.Index(s, "-worker-")
	if dash <= 0 {
		return 0, false
	}
	var id int64
	if _, err := fmt.Sscanf(s[:dash], "%d", &id); err != nil || id <= 0 {
		return 0, false
	}
	return id, true
}

// f239IntentFromSessionID extracts the intent id from a worker session id. Used only
// to label the log line; a parse failure yields 0 rather than suppressing the line.
func f239IntentFromSessionID(sessionID string) int64 {
	i := strings.Index(sessionID, "-worker-i")
	if i < 0 {
		return 0
	}
	var id int64
	if _, err := fmt.Sscanf(sessionID[i+len("-worker-i"):], "%d", &id); err != nil {
		return 0
	}
	return id
}
