// ---------- F250 (R296): the baseline must be MEASURED, not remembered ----------
//
// WHY THIS FILE EXISTS. gate.go used to judge a stall against a constant, 4.17
// findings per 100 completed intents, quoted from R266. R296 re-measured that
// number against production and it is WRONG by a factor of ~2.4 for the task the
// gate actually watches:
//
//	task 14, last 7 days  ......................... 38 findings / 2217 intents
//	                                               = 1.71 per 100   (not 4.17)
//	same task, 2026-11-13 ......................... 204 intents, 0 findings
//	same task, per-day rate ....................... 0.00 … 4.17 … 16.67  (34x swing)
//
// The 4.17 figure was contaminated three ways: it was a POOLED number (every task
// summed), it was computed over a window whose task mix no longer exists, and it
// was treated as a stable constant when the per-day rate for a SINGLE task swings
// by more than an order of magnitude. R296's verdict is the one implemented here:
// a constant cannot represent this quantity, so stop hardcoding it and MEASURE it.
//
// WHAT REPLACED IT, and why the shape changed from a rate to a GAP.
//
// The old WARN condition was "sample >= 20 completions AND findings == 0 in that
// window". Measured against the same 7 days of production, that condition holds
// for 1906 of 2339 windows — 81.5%. A signal that is true four times out of five
// is not a signal; it is a constant, and it trains operators to ignore the exact
// line the gate exists to make them read.
//
// The honest discriminator is not "did this window contain a finding" (they
// usually do not) but "how long has this task gone without one, compared to how
// long it NORMALLY goes". That is a distribution question, and it is answerable
// from the same table:
//
//	task 14 inter-finding gap, 44 gaps ....... p50 1.01h  p90 15.09h  max 38.88h
//
// So: 8.5h of silence is BELOW p90 and must not alert (R296: "8.5h 不该触发一级
// 告警"); a gap beyond max is genuinely outside anything this task has ever done
// and must alert. Percentiles instead of a magic rate, per task instead of pooled.
//
// WHAT IS STILL NOT CLAIMED. A gap distribution is a statement about finding
// CHURN, and churn requires a task that hunts findings at all. R296 established
// that task 14's six open goals are capacity/coverage goals (Windows/Android/game-
// engine reversing, a 10M-function Luminа target, throughput work) with NO
// vulnerability-discovery goal among them, so findings=0 for task 14 is CORRECT
// behaviour, not a stall. A distribution cannot be told from a mission that never
// produces that class of finding — which is why the ALERT text below says "说明
// 这已超出历史范围" and never "findings 缺失 = 停滞". The gate reports the
// deviation; it does not diagnose it, because it cannot.
//
// PURE OBSERVATION, and CHEAP. This file only READS: two aggregate queries, one
// on process start (asynchronously, so a slow DB cannot delay startup) and then at
// most once per refresh interval. It never writes, never gates work, and a failure
// to measure degrades to the measured-production defaults below rather than to a
// wrong constant.
package stall

import (
	"context"
	"database/sql"
	"fmt"
	"log"
	"os"
	"strings"
	"sync"
	"time"
)

// Measured production defaults (task 14, 44 gaps, re-measured by R296 on
// 2026-11-20). Used ONLY when the DB cannot be measured, and logged as such so an
// operator can always tell a measured threshold from a fallback one.
const (
	defaultGapP90 = 15*time.Hour + 5*time.Minute  // 15.09h
	defaultGapMax = 38*time.Hour + 52*time.Minute // 38.88h
)

const (
	// baselineLookbackEnv bounds the window the distribution is measured over.
	// 30 days: long enough to include a full healthy/idle cycle (the R296 gap
	// max of 38.88h spans a weekend), short enough that a retired task mix stops
	// contaminating the estimate — which is exactly the failure 4.17 suffered.
	baselineLookbackEnv = "ARTEX_STALL_BASELINE_LOOKBACK"
	defaultLookback     = 30 * 24 * time.Hour

	// baselineRefreshEnv is how often the cached distribution is re-measured.
	// One hour: the quantity is a percentile over weeks, so re-measuring it every
	// intent would be pure load for no information. Env-overridable so R296's own
	// verification can force a refresh.
	baselineRefreshEnv = "ARTEX_STALL_BASELINE_REFRESH"
	defaultRefresh     = time.Hour

	gapP90Env = "ARTEX_STALL_GAP_P90"
	gapMaxEnv = "ARTEX_STALL_GAP_MAX"

	// baselineQueryTimeout bounds the measurement so a wedged DB cannot leave a
	// goroutine (and a connection) hanging behind an otherwise healthy process.
	baselineQueryTimeout = 10 * time.Second
)

// Baseline is the measured reference distribution for the gate's thresholds.
//
// GapP90 / GapMax are the inter-finding gap percentiles of the reference window.
// Measured is false when these came from the defaults instead of the DB — the
// WARN text says which, because a threshold an operator cannot attribute is a
// threshold they cannot argue with.
type Baseline struct {
	// Scope is "task" when the percentiles came from this task's own history, or
	// "pooled" when they came from every task summed (or the task had too few gaps to
	// have a percentile of its own). The WARN text prints it, because a task judged
	// against pooled history has a tighter reference and must not be read as if it
	// were judged against itself.
	Scope      string
	GapP50     time.Duration
	GapP90     time.Duration
	GapMax     time.Duration
	Gaps       int     // samples the percentiles were computed from
	PooledRate float64 // pooled findings per 100 completions (context, never a threshold)
	Intents    int     // completions in the window
	Findings   int     // findings in the window
	Lookback   time.Duration
	Measured   bool
	MeasuredAt time.Time
}

// Interval is the measured window, for the log line.
func (b Baseline) Interval() string {
	return fmt.Sprintf("scope=%s lookback=%v gaps=%d p50=%.2fh p90=%.2fh max=%.2fh pooled_rate=%.2f/100",
		b.Scope, b.Lookback, b.Gaps, b.GapP50.Hours(), b.GapP90.Hours(), b.GapMax.Hours(), b.PooledRate)
}

// rawBaseline is the un-interpreted result of one measurement, in the units the
// query returns (hours for the percentiles). Kept separate from Baseline so the
// SQL layer owns only SQL and the policy layer owns only policy — which is what
// makes the policy testable without a database.
type rawBaseline struct {
	p50Hours, p90Hours, maxHours float64
	gaps, intents, findings      int64
	// byTask holds the SAME percentiles computed per task. R296's thresholds are
	// task-specific (task 14: p90 15.09h max 38.88h) while the pooled distribution is
	// much tighter (p90 7.05h max 154.99h), so judging every task against the pooled
	// p90 would fire at 8.5h — exactly the over-alerting R296 rejected. A task's own
	// history is the only honest reference for that task.
	byTask map[int64]rawTaskGaps
}

// rawTaskGaps is one task's measured gap distribution.
type rawTaskGaps struct {
	gaps                         int64
	p50Hours, p90Hours, maxHours float64
}

// baselineSource supplies one measurement. Declared as an interface rather than
// taking *sql.DB so the thresholds can be tested against known numbers with no
// database, and so a caller can supply any pool it already owns.
type baselineSource interface {
	measure(ctx context.Context, lookback time.Duration) (rawBaseline, error)
}

// sqlBaselineSource is the production implementation: one aggregate query against
// the pool the engine already owns.
type sqlBaselineSource struct{ db *sql.DB }

// baselineTaskGapSQL measures the per-task distribution in one round trip.
const baselineTaskGapSQL = `
WITH g AS (
  SELECT task_id, created_at - lag(created_at) OVER (PARTITION BY task_id ORDER BY created_at) AS gap
  FROM findings
  WHERE created_at >= now() - $1::interval AND task_id IS NOT NULL
)
SELECT task_id, count(gap),
       percentile_cont(0.5) WITHIN GROUP (ORDER BY extract(epoch FROM gap)/3600.0),
       percentile_cont(0.9) WITHIN GROUP (ORDER BY extract(epoch FROM gap)/3600.0),
       max(extract(epoch FROM gap)/3600.0)
FROM g WHERE gap IS NOT NULL GROUP BY task_id`

func (s sqlBaselineSource) measure(ctx context.Context, lookback time.Duration) (rawBaseline, error) {
	var out rawBaseline
	var p50, p90, mx sql.NullFloat64
	var gaps, intents, findings sql.NullInt64
	interval := fmt.Sprintf("%d days", int(lookback.Hours()/24))
	err := s.db.QueryRowContext(ctx, baselineGapSQL, interval).
		Scan(&p50, &p90, &mx, &gaps, &intents, &findings)
	if err != nil {
		return out, err
	}
	if !p50.Valid {
		p50.Float64 = 0
	}
	if !p90.Valid {
		p90.Float64 = 0
	}
	if !mx.Valid {
		mx.Float64 = 0
	}
	out = rawBaseline{
		p50Hours: p50.Float64, p90Hours: p90.Float64, maxHours: mx.Float64,
		gaps: gaps.Int64, intents: intents.Int64, findings: findings.Int64,
	}
	// The per-task query is a second round trip, and it is allowed to fail on its own:
	// pooled thresholds are still usable, so a failure here degrades the SCOPE of the
	// thresholds without losing the measurement.
	rows, err := s.db.QueryContext(ctx, baselineTaskGapSQL, interval)
	if err != nil {
		log.Printf("[stall][baseline] 按任务分布查询失败（退回 pooled 阈值）: %v", err)
		return out, nil
	}
	defer rows.Close()
	for rows.Next() {
		var id int64
		var n sql.NullInt64
		var tp50, tp90, tmax sql.NullFloat64
		if err := rows.Scan(&id, &n, &tp50, &tp90, &tmax); err != nil {
			log.Printf("[stall][baseline] 按任务分布解析失败（退回 pooled 阈值）: %v", err)
			return out, nil
		}
		if out.byTask == nil {
			out.byTask = map[int64]rawTaskGaps{}
		}
		out.byTask[id] = rawTaskGaps{
			gaps: n.Int64, p50Hours: tp50.Float64, p90Hours: tp90.Float64, maxHours: tmax.Float64,
		}
	}
	if err := rows.Err(); err != nil {
		log.Printf("[stall][baseline] 按任务分布读取中断（退回 pooled 阈值）: %v", err)
	}
	return out, nil
}

// baselineGapSQL measures the whole distribution in ONE round trip: percentiles of
// the inter-finding gap plus the pooled rate and its denominator. One query means
// the percentiles and the rate cannot come from different moments.
//
// The gap percentile is computed over ALL findings in the window, not per task:
// per-task percentiles need the task id, which the gate holds as a string while
// the column is bigint, and a per-task pool would also collapse to zero samples
// for any task with fewer than two findings. Pooling the gaps is the conservative
// choice — it can only make the threshold LOOSER than a single quiet task's own
// distribution, and looser is the safe direction for a WARN that must not cry wolf.
const baselineGapSQL = `
WITH g AS (
  SELECT created_at - lag(created_at) OVER (ORDER BY created_at) AS gap
  FROM findings
  WHERE created_at >= now() - $1::interval
), d AS (
  SELECT count(gap) AS n,
         percentile_cont(0.5) WITHIN GROUP (ORDER BY extract(epoch FROM gap)/3600.0) AS p50,
         percentile_cont(0.9) WITHIN GROUP (ORDER BY extract(epoch FROM gap)/3600.0) AS p90,
         max(extract(epoch FROM gap)/3600.0) AS mx
  FROM g WHERE gap IS NOT NULL
), i AS (
  SELECT count(*) AS intents FROM exploration_nodes
  WHERE kind='intent' AND state IN ('done','exhausted') AND completed_at IS NOT NULL
    AND completed_at >= now() - $1::interval
), f AS (
  SELECT count(*) AS findings FROM findings
  WHERE created_at >= now() - $1::interval
)
SELECT (SELECT p50 FROM d), (SELECT p90 FROM d), (SELECT mx FROM d), (SELECT n FROM d),
       (SELECT intents FROM i), (SELECT findings FROM f)`

// baselineCache holds the last measured Baseline behind a mutex, so the hot path
// (Observe, called from every worker completion) reads a value without touching
// the DB. Refresh is single-flight: only one measurement runs at a time, and a
// stale-but-present value keeps being served while it runs.
type baselineCache struct {
	mu       sync.Mutex
	cur      Baseline
	byTask   map[int64]Baseline // measured per-task distributions, keyed by DB task id
	src      baselineSource
	lookback time.Duration
	refresh  time.Duration
	inflight bool
	now      func() time.Time
}

// defaultBaseline is the process-wide cache. One per process is correct: there is
// exactly one production database behind these numbers.
var defaultBaseline = newBaselineCache(nil)

func newBaselineCache(src baselineSource) *baselineCache {
	c := &baselineCache{
		src:      src,
		lookback: durationEnv(baselineLookbackEnv, defaultLookback),
		refresh:  durationEnv(baselineRefreshEnv, defaultRefresh),
		now:      time.Now,
	}
	c.cur = fallbackBaseline(c.lookback)
	return c
}

// fallbackBaseline is the un-measured baseline: the production percentiles R296
// measured, explicitly flagged Measured=false so the log never presents a constant
// as if it had been derived. This is the ONLY place a gap threshold is written as
// a literal, and it exists so the gate still works before the first query returns.
func fallbackBaseline(lookback time.Duration) Baseline {
	return Baseline{
		Scope:    "pooled",
		GapP50:   time.Hour,
		GapP90:   durationEnv(gapP90Env, defaultGapP90),
		GapMax:   durationEnv(gapMaxEnv, defaultGapMax),
		Lookback: lookback,
		Measured: false,
	}
}

// durationEnv parses a positive Go duration, logging (not failing) on bad input —
// an observation knob must never be able to stop the process.
func durationEnv(key string, def time.Duration) time.Duration {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return def
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		log.Printf("[stall][baseline] 忽略非法 %s=%q（用默认 %v）", key, raw, def)
		return def
	}
	return d
}

// attachBaselineQuerier wires the production pool. Called once from the engine; a
// nil querier leaves the gate on the fallback baseline, which is the honest state
// when there is no database to measure.
func attachBaselineSource(src baselineSource) {
	defaultBaseline.mu.Lock()
	defaultBaseline.src = src
	defaultBaseline.mu.Unlock()
	// First measurement happens in the background: the engine must not block on a
	// DB round trip at startup, and one query per process (not per task, not per
	// intent) is the whole performance budget of this file.
	defaultBaseline.refreshAsync()
}

// get returns the current baseline, kicking a refresh when it has expired. Never
// blocks: the hot path must not wait on a query, and a stale percentile is far
// better than a stalled worker.
func (c *baselineCache) get() Baseline {
	c.mu.Lock()
	cur := c.cur
	stale := cur.MeasuredAt.IsZero() || c.now().Sub(cur.MeasuredAt) >= c.refresh
	c.mu.Unlock()
	if stale {
		c.refreshAsync()
	}
	return cur
}

// refreshAsync starts a measurement unless one is already running.
func (c *baselineCache) refreshAsync() {
	c.mu.Lock()
	if c.inflight || c.src == nil {
		c.mu.Unlock()
		return
	}
	c.inflight = true
	c.mu.Unlock()
	go func() {
		defer func() {
			c.mu.Lock()
			c.inflight = false
			c.mu.Unlock()
		}()
		c.measure()
	}()
}

// measure runs the query and swaps in the result. On any error it KEEPS the
// previous value (and the fallback before the first success): a DB hiccup must not
// silently move the thresholds, and it must never take the process down.
func (c *baselineCache) measure() {
	c.mu.Lock()
	src, lookback := c.src, c.lookback
	c.mu.Unlock()
	if src == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), baselineQueryTimeout)
	defer cancel()
	raw, err := src.measure(ctx, lookback)
	if err != nil {
		log.Printf("[stall][baseline] 基线测量失败（保留上次值，阈值不动）: %v", err)
		return
	}
	// A window with fewer than two gaps has no percentile to speak of; saying so is
	// better than reporting p90=0, which would warn on every task immediately.
	if raw.p90Hours <= 0 || raw.maxHours <= 0 || raw.gaps < 2 {
		log.Printf("[stall][baseline] 参考窗口样本不足(gaps=%d)，保持上次基线", raw.gaps)
		return
	}
	b := Baseline{
		Scope:    "pooled",
		GapP50:   hours(raw.p50Hours),
		GapP90:   hours(raw.p90Hours),
		GapMax:   hours(raw.maxHours),
		Gaps:     int(raw.gaps),
		Intents:  int(raw.intents),
		Findings: int(raw.findings),
		Lookback: lookback,
		Measured: true,
	}
	if raw.intents > 0 {
		b.PooledRate = float64(raw.findings) * 100 / float64(raw.intents)
	}
	// Env overrides win over measurement, so an operator can pin a threshold during
	// an incident without editing code — and the log says the pin took effect.
	if v, ok := envDuration(gapP90Env); ok {
		b.GapP90 = v
	}
	if v, ok := envDuration(gapMaxEnv); ok {
		b.GapMax = v
	}
	// A max below p90 is an unusable pair (it would make ALERT unreachable); widen
	// max to p90 rather than emit a threshold that can never fire.
	if b.GapMax < b.GapP90 {
		b.GapMax = b.GapP90
	}
	b.MeasuredAt = c.now()
	// Convert the per-task rows once, at measurement time, so the hot path does no
	// arithmetic: a task's thresholds are looked up as-is.
	tasks := make(map[int64]Baseline, len(raw.byTask))
	for id, t := range raw.byTask {
		// A task needs at least two gaps for a percentile; below that there is nothing
		// to speak of and the pooled reference is the honest fallback.
		if t.gaps < 2 || t.p90Hours <= 0 || t.maxHours <= 0 {
			continue
		}
		tb := Baseline{
			Scope: "task",
			// GapP50 of a task is its own median; the rest of the fields describe the
			// window, which is shared with the pooled measurement.
			GapP50: hours(t.p50Hours), GapP90: hours(t.p90Hours), GapMax: hours(t.maxHours),
			Gaps: int(t.gaps), Intents: b.Intents, Findings: b.Findings,
			Lookback: lookback, PooledRate: b.PooledRate, Measured: true, MeasuredAt: b.MeasuredAt,
		}
		if tb.GapMax < tb.GapP90 {
			tb.GapMax = tb.GapP90
		}
		if v, ok := envDuration(gapP90Env); ok {
			tb.GapP90 = v
		}
		if v, ok := envDuration(gapMaxEnv); ok {
			tb.GapMax = v
		}
		tasks[id] = tb
	}
	c.mu.Lock()
	c.cur = b
	c.byTask = tasks
	c.mu.Unlock()
	// Logged on every successful measurement: a baseline whose derivation is not in
	// the log is a baseline an operator has to trust blindly, which is precisely how
	// 4.17 survived for months.
	log.Printf("[stall][baseline] 动态基线已更新: %s", b.Interval())
}

func envDuration(key string) (time.Duration, bool) {
	raw := strings.TrimSpace(os.Getenv(key))
	if raw == "" {
		return 0, false
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		return 0, false
	}
	return d, true
}

func hours(h float64) time.Duration {
	if h <= 0 {
		return 0
	}
	return time.Duration(h * float64(time.Hour))
}

// CurrentBaseline returns the current reference distribution and whether it has
// actually been MEASURED (false ⇒ fallback defaults, or an env-pinned threshold).
//
// Exported so the other observation ledgers (agent's settlement ledger, F250/R296)
// print the SAME measured baseline the gate judges against — one number, one
// derivation, no second private copy that could silently disagree. The bool is
// load-bearing: a caller must be able to say "未测量" instead of presenting a
// default as if it had been derived from data.
func CurrentBaseline() (Baseline, bool) {
	b := defaultBaseline.get()
	return b, b.Measured
}

// AttachSource wires the production pool and starts the first measurement in the
// background. Nil is safe and leaves the gate on the fallback baseline, which is the
// honest state when there is no database to measure. Callers should invoke it once,
// at engine construction.
func AttachSource(src *sql.DB) {
	if src == nil {
		return
	}
	attachBaselineSource(sqlBaselineSource{db: src})
}

// Lookback is the window the current baseline was measured over (for operators and
// for tests that assert the env knob took effect).
func Lookback() time.Duration {
	defaultBaseline.mu.Lock()
	defer defaultBaseline.mu.Unlock()
	return defaultBaseline.lookback
}

// ForTask returns the thresholds that apply to one task, choosing that task's OWN
// measured distribution when it has one and the pooled measurement otherwise.
//
// The distinction is not cosmetic. Measured on 2026-11-20: task 14 p90=15.09h /
// max=38.88h, while the pooled distribution is p90=7.05h / max=154.99h. Judging
// task 14 against the pooled p90 would fire at 8.5h — precisely the "8.5h 不该触发
// 一级告警" complaint R296 filed — so a per-task reference is what makes the fix
// actually satisfy the requirement rather than merely re-parameterise it.
//
// An unknown or unsampled task gets the pooled baseline with Scope="pooled", so the
// log always says which reference was used.
func ForTask(taskID string) Baseline {
	c := defaultBaseline
	c.mu.Lock()
	cur, byTask := c.cur, c.byTask
	c.mu.Unlock()
	if id, ok := parseTaskID(taskID); ok {
		if b, found := byTask[id]; found {
			return b
		}
	}
	if cur.Measured {
		return cur
	}
	cur.Scope = "pooled"
	return cur
}

// parseTaskID maps the engine's task id (a decimal string, see Manager: Task.ID is
// strconv.FormatInt of the DB id) to the DB's bigint task_id. Anything else yields
// false and falls back to the pooled reference rather than guessing.
func parseTaskID(taskID string) (int64, bool) {
	s := strings.TrimSpace(taskID)
	if s == "" {
		return 0, false
	}
	var id int64
	for i := 0; i < len(s); i++ {
		if s[i] < '0' || s[i] > '9' {
			return 0, false
		}
		id = id*10 + int64(s[i]-'0')
	}
	if id <= 0 {
		return 0, false
	}
	return id, true
}

// taskBaseline is ForTask against a specific cache (tests and diagnostics).
func (c *baselineCache) taskBaseline(id int64) Baseline {
	c.mu.Lock()
	cur, byTask := c.cur, c.byTask
	c.mu.Unlock()
	if b, ok := byTask[id]; ok {
		return b
	}
	cur.Scope = "pooled"
	return cur
}
