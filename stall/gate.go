// Package stall implements the anti-stall gate (F239 / R266 建议 3, 阈值重定 F250/R296).
//
// WHY THIS EXISTS. R266 measured a business stall that nobody noticed: over 5h22m
// the engine completed 159 intents and produced ZERO findings. Two signals had both
// failed silently at the same time:
//
//   - done_pct            — how many completed intents finished as `done` rather
//     than `exhausted`/`blocked`. It fell to 0%.
//   - findings churn      — whether completion still produces findings at all.
//
// Neither is an error the code could log, because neither is a failure of any single
// operation: every intent "succeeded" in the sense that it ran, wrote facts/assets
// back, and reached a terminal state. The stall was only visible as a signal ACROSS
// many intents, so nothing in the per-run path could assert it. This gate is that
// assertion: it accumulates terminal outcomes and emits one line (INFO at a cadence,
// WARN/ALERT when silence runs past the measured historical range).
//
// ---------- F250 (R296): the threshold was wrong, and the baseline was FICTION ----------
//
// This gate shipped judging silence against "4.17 findings per 100 completed
// intents", a constant quoted from R266. R296 re-measured production and that
// number is not a property of the task this gate watches:
//
//	task 14, last 7 days ......  38 findings / 2217 intents = 1.71 per 100  (≠ 4.17)
//	task 14, 2026-11-13 .......  204 intents, 0 findings  (a full day at zero)
//	task 14, per-day rate .....  0.00 … 4.17 … 16.67 per 100  (order-of-magnitude swing)
//
// The constant was contaminated: POOLED across every task, measured in a window
// whose task mix no longer exists, and treated as stable when a single task's daily
// rate moves by 34x. Worse, the condition it drove — "20 completions with zero
// findings" — is TRUE 81.5% of the time in normal production (1906 of 2339 windows
// over the same 7 days). A signal that fires four times in five is a constant, and
// it taught operators to skip the one line the gate exists to make them read.
//
// R296's two verdicts are both implemented here:
//
//	① stop hardcoding a rate — MEASURE the reference distribution (baseline.go);
//	② judge SILENCE against its own distribution: p90 is the warning line, max is
//	   the alert line, so 8.5h of gap (below p90=15.09h) says nothing, exactly as
//	   R296 requires, while a gap beyond anything the history contains still fires.
//
// WHAT IS STILL NOT CLAIMED. A gap threshold compares churn to churn; it does not
// establish that silence is a DEFECT. R296 showed task 14's open goals are all
// capacity/coverage targets (Windows/Android/game-engine reversing, a 10M-function
// Luminа target, throughput work) with no vulnerability-discovery goal among them,
// so findings=0 there is CORRECT. The ALERT therefore reports "this deviation is
// outside the historical range" and deliberately does NOT say "findings 缺失=停滞".
// The gate reports; it cannot diagnose, and pretending otherwise is the exact error
// that produced 4.17.
//
// WHAT IT DELIBERATELY IS NOT. No control flow, no gating, no throttling of work,
// no DB writes, and no counter that can influence a run. It reads the clock and two
// aggregate DB queries (see baseline.go: one per process, then hourly). It is pure
// observation: a bug in this package can only lose a log line, never stall or alter
// a task. That is the whole point of shipping it alongside the deeper fix — a gate
// that could itself block work would be a second failure mode.
//
// ---------- F245 (R271): the counter must be per TASK, not per process ----------
//
// R271 measured the defect in the shipped gate: it kept ONE process-wide
// accumulator, so a stall was only visible if the stalled task happened to run
// alone. Submitting "40 completions from a stalled task" INTERLEAVED with "1 finding
// from a healthy task" produced WARN=0 at every sample size (10/20/40/100): each
// healthy finding reset the process-wide `findings` total, and the WARN condition is
// "sample floor reached AND findings == 0 across the whole window". One finding from
// any healthy task therefore "rescued" everyone. Only when the stalled task finished
// FIRST, before the healthy one started, did the WARN appear — i.e. under real
// multi-task concurrency it could never surface at all, which exactly cancels the
// value of the F239 fix it was built to observe.
//
// The root error is that a stall is a property of ONE task: "this task completed N
// intents and produced nothing". It was being measured as a property of the process.
// The fix is the obvious one — accumulate per task. F250 keeps that isolation for the
// clock: each task's silence streak starts and restarts on ITS OWN completions and
// findings, so a neighbour's finding cannot shorten another task's gap.
package stall

import (
	"fmt"
	"sync"
	"time"
)

// minSample is the number of completed intents (of the SAME task) below which the
// silence signal is not judged at all. Rationale: a task that has just started has
// no history with this gate, and an early finding-free run is normal — warning on it
// would train operators to ignore the line (the exact failure R296 measured in the
// old ratio rule, at 81.5%).
//
// F245: this floor is per task. A healthy task neighbouring a stalled one can no
// longer top up the stalled task's sample either.
const minSample = 20

// maxTasks bounds the per-task table. Without a bound, per-task accumulation
// would trade one bug for another: a long-lived process that starts many tasks
// would grow the map forever (an operator-visible leak in a package that is
// supposed to be pure observation). 128 is far above the engine's realistic
// concurrent task count while still a hard ceiling.
//
// Eviction is least-recently-observed, not FIFO: a task that is actively
// completing intents has just touched its entry, so it is never the oldest
// candidate. That keeps the entry of a LIVE stall alive as long as its task
// keeps producing completions — which is exactly the window where its WARN
// matters. An evicted entry loses only its accumulated counters; the task
// re-enters on its next completion.
const maxTasks = 128

// gapRepeatThrottle is the minimum wall-clock separation between two reports of the
// SAME level for the same task. R266 measured a persisting stall over 159
// completions; re-reporting on every completion would bury the first line, which
// hides the signal as effectively as no line at all.
//
// F250 replaced the old count-based cadence (every 10 completions) with a
// clock-based one because the signal itself is now a duration: a task completing
// quickly would otherwise re-report several times an hour, and a task completing
// once every 2h would under-report a gap that is, by then, many hours old.
const gapRepeatThrottle = time.Hour

// silenceLevel is how far a task's observed silence has run past its history.
type silenceLevel int

const (
	levelNone  silenceLevel = iota // below p90 (or below the sample floor)
	levelWarn                      // beyond p90, within max — worth a look
	levelAlert                     // beyond max — outside anything history contains
)

func (l silenceLevel) String() string {
	switch l {
	case levelWarn:
		return "WARN"
	case levelAlert:
		return "ALERT"
	default:
		return "none"
	}
}

// Stats is the accumulation the gate judges. It is exported (and returned by
// Snapshot) so a test and an operator can both see exactly what the decision was
// based on — a gate whose inputs are invisible is not auditable.
type Stats struct {
	Completed int // terminal intents observed (done/exhausted/blocked/stopped)
	Done      int // subset that finished as `done` (not budget-exhausted)
	Findings  int // findings written across those intents
}

// taskStat is one task's accumulation plus its own throttle state.
//
// F245: the counters live here, per task, so two tasks cannot throttle each other
// and a WARN from task A cannot be suppressed by task B's completion count.
//
// F250: silentSince is the time this task's CURRENT finding-free streak began —
// set on its first observed completion and restarted at every finding it writes.
// It is "observed" silence, not "true" silence: a gap that began before this
// process started is understated here, and the log says 观测 for that reason.
type taskStat struct {
	stats       Stats
	progress    int // F403: general-mode progress writes (deliverables + facts)
	silentSince time.Time
	lastLevel   silenceLevel
	lastEmit    time.Time
	seen        uint64 // gate-global observation sequence, for LRU eviction
}

// Gate accumulates terminal intent outcomes and reports the anti-stall signals.
//
// It is safe for concurrent use because the engine completes intents from many
// worker goroutines at once; a lost update would corrupt exactly the signal this
// exists to watch.
type Gate struct {
	mu     sync.Mutex
	byTask map[string]*taskStat // F245: keyed by task id — see the package comment
	seq    uint64               // monotonic counter feeding taskStat.seen (LRU)
	everyN int
	logf   func(format string, args ...any)
	// now and baseline are injected rather than read directly so a test can drive
	// the clock and supply a known distribution without a database. Production
	// leaves both nil and gets time.Now plus the cached measured baseline.
	now      func() time.Time
	baseline func(taskID string) Baseline
}

// New returns a gate that emits one INFO line every everyN completed intents.
// everyN <= 0 disables the periodic line but NOT the report (the report is the
// part that matters; the cadence is only for eyeballing a healthy trend).
// logf is injected rather than using the standard logger directly so tests can
// capture output without touching global state.
func New(everyN int, logf func(format string, args ...any)) *Gate {
	if logf == nil {
		logf = func(string, ...any) {}
	}
	return &Gate{byTask: make(map[string]*taskStat), everyN: everyN, logf: logf}
}

// clock returns the gate's time source.
func (g *Gate) clock() time.Time {
	if g.now != nil {
		return g.now()
	}
	return time.Now()
}

// ref returns the reference distribution the decision is made against. It is
// PER TASK by default: one task's measured history is the only honest reference for
// that task (see ForTask — the pooled p90 is 7.05h against task 14's 15.09h, and
// judging the latter by the former would alert at 8.5h, which R296 rejects).
func (g *Gate) ref(taskID string) Baseline {
	if g.baseline != nil {
		return g.baseline(taskID)
	}
	return ForTask(taskID)
}

// Observe records one terminal intent of taskID. state is the intent state the
// engine settled ("done", "exhausted", "blocked", "stopped"); findings is how
// many findings that run wrote (agent.WriteCounts.Findings).
//
// Callers pass the state rather than a bool so the done_pct denominator cannot
// drift from the engine's own vocabulary: an unknown state still counts as
// completed (it is terminal) and simply is not counted as done.
//
// An empty taskID falls into a single shared bucket, which reproduces the old
// pre-F245 process-wide behaviour — a deliberate safe degradation for any caller
// that has no task identity, rather than a panic on the hot path.
func (g *Gate) Observe(taskID, state string, findings int) {
	if g == nil {
		return // nil gate = observation disabled; never a panic on the hot path
	}
	now := g.clock()
	base := g.ref(taskID)

	g.mu.Lock()
	g.seq++
	st := g.statForLocked(taskID)
	st.stats.Completed++
	if state == "done" {
		st.stats.Done++
	}
	if findings > 0 {
		st.stats.Findings += findings
		// A finding ends the streak: the task demonstrably still produces them, so
		// the silence clock restarts here rather than at process start. Reset the
		// alert latch too (AX-05) so a future silence streak can emit WARN again
		// after an earlier ALERT.
		st.silentSince = now
		st.lastLevel = levelNone
		st.lastEmit = time.Time{}
	} else if st.silentSince.IsZero() {
		// First observation of this task: the streak starts now. Understating a gap
		// that predates the process is the safe direction (no false ALERT on boot).
		st.silentSince = now
	}
	s := st.stats
	silence := now.Sub(st.silentSince)

	// The decision is a DURATION against a measured distribution, and it needs both
	// a floor (is this task's history big enough to judge?) and a baseline (has it
	// run past what this system normally does?).
	level := levelNone
	if s.Completed >= minSample {
		switch {
		case silence > base.GapMax:
			level = levelAlert
		case silence > base.GapP90:
			level = levelWarn
		}
	}
	// If the effective level fell below the previously emitted level (e.g. a
	// refreshed baseline widened GapMax above the current silence), lower
	// lastLevel so WARN repeats and future escalations are never permanently
	// silenced (AX-05).
	if level < st.lastLevel {
		st.lastLevel = level
		if level == levelNone {
			st.lastEmit = time.Time{}
		}
	}
	// Throttle: a NEW level always speaks immediately (escalation must never wait);
	// a persisting level re-speaks at most once per gapRepeatThrottle so the first
	// line stays findable in a tail.
	fire := false
	var firedLevel silenceLevel
	if level != levelNone && level > st.lastLevel {
		fire, firedLevel = true, level
	} else if level != levelNone && level == st.lastLevel &&
		now.Sub(st.lastEmit) >= gapRepeatThrottle {
		fire, firedLevel = true, level
	}
	if fire {
		st.lastEmit = now
		st.lastLevel = level
	}
	st.seen = g.seq
	g.mu.Unlock()

	g.report(taskID, s, silence, level, firedLevel, fire, base)
}

// ObserveGeneral tracks terminal intent completion for non-security ("general") tasks.
// It preserves per-task done_pct cadence logging and progress silence tracking without
// emitting false vulnerability-silence WARN/ALERT lines when findings==0 (resolving
// the R296 misdiagnosis structurally). progressWrites is typically
// wrote.Deliverables + wrote.Facts.
func (g *Gate) ObserveGeneral(taskID, state string, progressWrites int) {
	if g == nil {
		return
	}
	now := g.clock()

	g.mu.Lock()
	g.seq++
	st := g.statForLocked(taskID)
	st.stats.Completed++
	if state == "done" {
		st.stats.Done++
	}
	if progressWrites > 0 {
		st.progress += progressWrites
		st.silentSince = now
		st.lastLevel = levelNone
		st.lastEmit = time.Time{}
	} else if st.silentSince.IsZero() {
		st.silentSince = now
	}
	s := st.stats
	progress := st.progress
	silence := now.Sub(st.silentSince)
	st.seen = g.seq
	g.mu.Unlock()

	if s.Completed < minSample {
		return
	}
	if g.everyN > 0 && s.Completed%g.everyN == 0 {
		g.logf("[stall] 通用任务观测(task %s)：已完成 %d 个 intent，产出写入 %d（done_pct=%.1f%%，距上次产出=%.2fh）",
			taskID, s.Completed, progress, s.DonePct(), silence.Hours())
	}
}

// statForLocked returns taskID's entry, creating it (and evicting the
// least-recently-observed task when the table is full). Caller holds g.mu.
func (g *Gate) statForLocked(taskID string) *taskStat {
	if st := g.byTask[taskID]; st != nil {
		st.seen = g.seq
		return st
	}
	if len(g.byTask) >= maxTasks {
		g.evictOldestLocked()
	}
	st := &taskStat{seen: g.seq}
	g.byTask[taskID] = st
	return st
}

// evictOldestLocked drops the entry with the smallest g.seq stamp. Caller holds
// g.mu. See maxTasks for why the policy is LRU rather than FIFO.
func (g *Gate) evictOldestLocked() {
	var oldestID string
	var oldestSeen uint64
	first := true
	for id, st := range g.byTask {
		if first || st.seen < oldestSeen {
			oldestID, oldestSeen, first = id, st.seen, false
		}
	}
	if !first {
		delete(g.byTask, oldestID)
	}
}

// report emits the cadence INFO line and (throttled) the silence report.
//
// The report text states the MEASURED thresholds it compared against, because a
// threshold an operator cannot attribute is one they cannot argue with — and an
// unattributable number is exactly how 4.17 survived for months. When the baseline
// could not be measured (no DB yet), it says so instead of presenting the fallback
// as if it had been derived.
func (g *Gate) report(taskID string, s Stats, silence time.Duration, level, firedLevel silenceLevel, fire bool, base Baseline) {
	if s.Completed < minSample {
		return
	}
	if fire {
		prov := "动态基线"
		if !base.Measured {
			prov = "兜底值(未能量测: 库不可用/样本不足)"
		}
		// Deliberately phrased as a DEVIATION report, never as a diagnosis: R296
		// established that zero findings can be correct behaviour (task 14's goals are
		// capacity/coverage goals), so the line must not assert "停滞".
		meta := fmt.Sprintf("%s 参考=%s p90=%.2fh max=%.2fh 参考窗口=%v 样本=%d",
			prov, base.Scope, base.GapP90.Hours(), base.GapMax.Hours(), base.Lookback, base.Gaps)
		switch firedLevel {
		case levelAlert:
			g.logf("[stall][ALERT] 反停滞门禁告警(一级, task %s)：观测空档 %.2fh 已超出历史最大 %.2fh（%s）。"+
				"该任务已完成 %d 个 intent，findings 增量 %d（findings/100=%.2f, done_pct=%.1f%%）。"+
				"这只说明「空档超出历史范围」，不等于「停滞」：若本任务目标本就不含漏洞发现，findings=0 是正常；"+
				"请先确认目标类型，再查 agents.run_seconds 是否与 worker 工作量不匹配、超时收尾是否真的写回。",
				taskID, silence.Hours(), base.GapMax.Hours(), meta,
				s.Completed, s.Findings, s.FindingsPer100(), s.DonePct())
		default:
			g.logf("[stall][WARN] 反停滞门禁触发(task %s)：观测空档 %.2fh 超过历史 p90(%.2fh) 但仍在 max(%.2fh) 内（%s）。"+
				"该任务已完成 %d 个 intent，findings 增量 %d（findings/100=%.2f, done_pct=%.1f%%）。"+
				"历史上有 10%% 的空档比这更长，属可解释范围；不作一级告警，仅提示关注。",
				taskID, silence.Hours(), base.GapP90.Hours(), base.GapMax.Hours(), meta,
				s.Completed, s.Findings, s.FindingsPer100(), s.DonePct())
		}
		return
	}
	// Only speak on the cadence so a healthy task does not flood the log with one
	// line per intent.
	if g.everyN > 0 && s.Completed%g.everyN == 0 {
		g.logf("[stall] 反停滞观测(task %s)：已完成 %d 个 intent，findings 增量 %d（findings/100=%.2f, done_pct=%.1f%%，观测空档=%.2fh）",
			taskID, s.Completed, s.Findings, s.FindingsPer100(), s.DonePct(), silence.Hours())
	}
}

// Snapshot returns the gate-wide totals: the sum over all tracked tasks.
//
// F245: this is the operator-facing aggregate (it keeps a single-stalled-task
// view identical to the pre-F245 numbers), NOT the input to any report decision —
// reports are decided per task. Because the table is bounded, the aggregate covers
// only tasks still resident; TaskSnapshot is the exact per-task view.
func (g *Gate) Snapshot() Stats {
	if g == nil {
		return Stats{}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	var total Stats
	for _, st := range g.byTask {
		total.Completed += st.stats.Completed
		total.Done += st.stats.Done
		total.Findings += st.stats.Findings
	}
	return total
}

// TaskSnapshot returns one task's accumulation (zero Stats when the task is not
// resident). Exported so a test — and an operator debugging a report — can see the
// exact per-task numbers the decision was made on.
func (g *Gate) TaskSnapshot(taskID string) Stats {
	if g == nil {
		return Stats{}
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	if st := g.byTask[taskID]; st != nil {
		return st.stats
	}
	return Stats{}
}

// TaskSilence returns how long taskID has been observed without a finding. Zero for
// a task that is not resident. Exported for the same reason as TaskSnapshot: the
// verdict must be auditable from the numbers that produced it.
func (g *Gate) TaskSilence(taskID string) time.Duration {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	st := g.byTask[taskID]
	if st == nil || st.silentSince.IsZero() {
		return 0
	}
	return g.clock().Sub(st.silentSince)
}

// TaskCount returns how many tasks are currently resident in the bounded table.
func (g *Gate) TaskCount() int {
	if g == nil {
		return 0
	}
	g.mu.Lock()
	defer g.mu.Unlock()
	return len(g.byTask)
}

// FindingsPer100 is the headline CHURN ratio, kept for the INFO trend line and for
// continuity with R266's arithmetic. It is deliberately NOT a threshold any more:
// R296 measured it at 1.71 for the task the gate watches and showed a single task's
// daily value swings from 0.00 to 16.67, so comparing it to a constant cannot work.
// It is reported, not judged.
func (s Stats) FindingsPer100() float64 {
	if s.Completed == 0 {
		return 0
	}
	return float64(s.Findings) * 100 / float64(s.Completed)
}

// DonePct is the share of completed intents that finished as `done` instead of
// being cut by a budget. R266 measured this at 0% during the stall (every
// intent exhausted its 1200s wall clock) against 57% at the healthy peak.
func (s Stats) DonePct() float64 {
	if s.Completed == 0 {
		return 0
	}
	return float64(s.Done) * 100 / float64(s.Completed)
}

// String renders the stats for a log line or a test failure message.
func (s Stats) String() string {
	return fmt.Sprintf("completed=%d done=%d findings=%d findings/100=%.2f done_pct=%.1f%%",
		s.Completed, s.Done, s.Findings, s.FindingsPer100(), s.DonePct())
}
