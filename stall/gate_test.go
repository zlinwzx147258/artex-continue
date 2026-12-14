package stall

import (
	"fmt"
	"strings"
	"sync"
	"testing"
	"time"
)

// recorder captures the gate's log lines. The gate is called from worker
// goroutines, so the mutex is not ceremony.
type recorder struct {
	mu   sync.Mutex
	line []string
}

func newRecorder() *recorder { return &recorder{} }

func (r *recorder) logf(f string, a ...any) {
	r.mu.Lock()
	defer r.mu.Unlock()
	// Collapse the format+args for substring assertions.
	if len(a) > 0 {
		r.line = append(r.line, fmt.Sprintf(f, a...))
		return
	}
	r.line = append(r.line, f)
}

func (r *recorder) all() []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	return append([]string(nil), r.line...)
}

// warns returns the report lines — WARN and ALERT alike. F250 added the escalation
// level, and a helper that only matched "WARN" would report the louder line as
// silence, which is the one mistake a gate test must never make.
func (r *recorder) warns() []string {
	var out []string
	for _, l := range r.all() {
		if strings.Contains(l, "WARN") || strings.Contains(l, "ALERT") {
			out = append(out, l)
		}
	}
	return out
}

// testClock is a settable time source, so the F250 tests drive silence durations
// exactly instead of sleeping. The gate takes it through the `now` field rather
// than a global, which is why the production path stays a plain time.Now.
type testClock struct{ t time.Time }

func newTestClock() *testClock {
	return &testClock{t: time.Date(2026, 11, 20, 12, 0, 0, 0, time.UTC)}
}

func (c *testClock) now() time.Time          { return c.t }
func (c *testClock) advance(d time.Duration) { c.t = c.t.Add(d) }

// testBaseline is the R296-measured production distribution for task 14
// (44 gaps: p50 1.01h, p90 15.09h, max 38.88h). Pinning it here means the tests
// assert against the same numbers the report cites, not invented ones.
func testBaseline() Baseline {
	// Written as decimal hours so the rendered text equals the production figures
	// (p90 15.09h, max 38.88h) exactly; 15h05m would print as 15.08 and quietly stop
	// the assertions below from meaning what they say.
	// float64(math.Round(...)) keeps the nanos exact so %.2f renders 15.09 / 38.88.
	return Baseline{
		GapP50: time.Duration(1.01 * float64(time.Hour)), GapP90: hours(15.09),
		GapMax: hours(38.88), Gaps: 44, Measured: true,
		Lookback: 30 * 24 * time.Hour,
	}
}

// newTestGate wires a gate to the test clock and the measured baseline. Both are
// injected: the gate's judgement must be reproducible without a DB and without a
// real clock, or the thresholds cannot be pinned by a regression test at all.
func newTestGate(c *testClock, everyN int, rec *recorder) *Gate {
	g := New(everyN, rec.logf)
	g.now = c.now
	g.baseline = func(string) Baseline { return testBaseline() }
	return g
}

// The gate must stay silent below the sample floor: a short run of finding-free
// completions is normal (R266 measured historical finding gaps up to 41h), and
// warning on it would train operators to ignore the line.
func TestGateSilentBelowSampleFloor(t *testing.T) {
	rec := newRecorder()
	g := newTestGate(newTestClock(), 1, rec)
	for i := 0; i < minSample-1; i++ {
		g.Observe("t1", "done", 0)
	}
	if got := rec.all(); len(got) != 0 {
		t.Fatalf("gate spoke %d times below the %d-intent floor; it must stay silent: %v", len(got), minSample, got)
	}
}

// The R266 shape: plenty of completed intents, zero findings. This is the
// assertion the whole package exists for — it must fire.
func TestGateWarnsOnZeroFindingsAtScale(t *testing.T) {
	rec := newRecorder()
	c := newTestClock()
	g := newTestGate(c, 0, rec)
	// R266 measured 159 completed intents and 0 findings, and 0% done_pct.
	for i := 0; i < 40; i++ {
		g.Observe("t1", "exhausted", 0)
	}
	// F250: silence is judged in TIME, not in completions. 8.5h is the R296 case
	// that must NOT alert; push past p90 (15.09h) so the WARN path is exercised.
	c.advance(16 * time.Hour)
	g.Observe("t1", "exhausted", 0)
	if len(rec.all()) == 0 {
		t.Fatal("no WARN emitted for a full finding-free window; the stall would stay invisible")
	}
	found := false
	for _, l := range rec.all() {
		if strings.Contains(l, "反停滞门禁触发") && strings.Contains(l, "stall") {
			found = true
		}
	}
	if !found {
		t.Fatalf("WARN line missing its stall marker: %v", rec.all())
	}
	if s := g.TaskSnapshot("t1"); s.DonePct() != 0 {
		t.Fatalf("done_pct=%.1f%%, want 0 (every intent exhausted)", s.DonePct())
	}
}

// A healthy rate must NOT warn — the gate has to distinguish "stalled" from
// "slower than usual" or it becomes noise.
func TestGateDoesNotWarnWhenFindingsFlow(t *testing.T) {
	rec := newRecorder()
	g := newTestGate(newTestClock(), 0, rec)
	for i := 0; i < 100; i++ {
		g.Observe("t1", "done", 1) // baseline-ish: 1 finding per intent
	}
	for _, l := range rec.all() {
		if strings.Contains(l, "WARN") {
			t.Fatalf("gate warned despite a healthy finding rate: %v", rec.all())
		}
	}
	if s := g.TaskSnapshot("t1"); s.FindingsPer100() != 100 {
		t.Fatalf("findings/100=%.2f, want 100", s.FindingsPer100())
	}
}

// ---------- F245 (R271): the red case ----------
//
// This is the defect exactly as R271 measured it: a stalled task and a healthy
// task submitted INTERLEAVED. Pre-F245 (one process-wide counter) the healthy
// task's single finding reset the shared `findings` total, so WARN stayed 0 at
// every sample size — the stall could never surface under concurrency.
//
// The test asserts the GREEN behaviour (per-task counters): the stalled task's
// own WARN fires as soon as ITS window reaches the floor, no matter what the
// healthy task wrote. It fails against the pre-F245 gate by construction.
func TestGateCrossTaskMaskingIsImpossible(t *testing.T) {
	for _, stalled := range []int{minSample - 9, minSample, 20, 40, 100} {
		t.Run(fmt.Sprintf("stalled=%d", stalled), func(t *testing.T) {
			rec := newRecorder()
			c := newTestClock()
			g := newTestGate(c, 0, rec)
			// Interleave: one healthy finding between every stalled completion.
			for i := 0; i < stalled; i++ {
				g.Observe("stalled-task", "exhausted", 0)
				g.Observe("healthy-task", "done", 1)
			}
			ss := g.TaskSnapshot("stalled-task")
			if ss.Completed != stalled || ss.Findings != 0 {
				t.Fatalf("stalled task stats=%s, want completed=%d findings=0", ss, stalled)
			}
			// The healthy task must never contaminate the stalled one.
			hs := g.TaskSnapshot("healthy-task")
			if hs.Completed != stalled || hs.Findings != stalled {
				t.Fatalf("healthy task stats=%s, want its own completed=%d findings=%d", hs, stalled, stalled)
			}
			// F250: reaching the floor is necessary but no longer sufficient — silence
			// must also exceed p90. Push the clock past it so the WARN is due.
			c.advance(16 * time.Hour)
			g.Observe("stalled-task", "exhausted", 0)
			gotWarns := rec.warns()
			if stalled < minSample {
				if len(gotWarns) != 0 {
					t.Fatalf("stalled=%d is below the %d floor but WARNed: %v", stalled, minSample, gotWarns)
				}
				return
			}
			if len(gotWarns) == 0 {
				t.Fatalf("stalled task produced %d finding-free completions interleaved with a healthy "+
					"task and WARN=0: a healthy task's finding masked the stall (the R271 defect)", stalled)
			}
			// The WARN must name the stalled task so an operator knows WHICH task to look at.
			named := false
			for _, l := range gotWarns {
				if strings.Contains(l, "stalled-task") {
					named = true
				}
				if strings.Contains(l, "healthy-task") {
					t.Fatalf("WARN blamed the healthy task: %q", l)
				}
			}
			if !named {
				t.Fatalf("WARN line does not carry the stalled task id (F245 requires it): %v", gotWarns)
			}
		})
	}
}

// The inverse direction: a stalled task must not suppress a healthy task's WARN
// either, and a task that DID write findings is never warned about. Together with
// the test above this pins that the two tasks are fully independent.
func TestGateTasksAreIndependentBothWays(t *testing.T) {
	rec := newRecorder()
	c := newTestClock()
	g := newTestGate(c, 0, rec)
	stalled := 0
	for i := 0; i < 30; i++ {
		g.Observe("a-stalled", "exhausted", 0)
		stalled++
		// A second stalled task reaches the floor at a different moment.
		if i >= 5 {
			g.Observe("b-stalled", "blocked", 0)
		}
		// A busy-but-healthy task interleaved throughout.
		g.Observe("c-healthy", "done", 2)
	}
	// F250: silence is a duration now, so make it exceed p90 (15.09h) for the two
	// stalled tasks. c-healthy writes findings on every completion, so its own
	// streak restarts each time and it must stay silent regardless.
	c.advance(16 * time.Hour)
	g.Observe("a-stalled", "exhausted", 0)
	g.Observe("b-stalled", "blocked", 0)
	g.Observe("c-healthy", "done", 2)
	warns := rec.warns()
	if len(warns) == 0 {
		t.Fatalf("two stalled tasks over %d interleaved completions produced no WARN: %v", stalled, rec.all())
	}
	var sawA, sawB bool
	for _, l := range warns {
		if strings.Contains(l, "c-healthy") {
			t.Fatalf("WARN blamed a task that wrote findings on every completion: %q", l)
		}
		sawA = sawA || strings.Contains(l, "a-stalled")
		sawB = sawB || strings.Contains(l, "b-stalled")
	}
	if !sawA || !sawB {
		t.Fatalf("each stalled task must warn for itself; sawA=%v sawB=%v lines=%v", sawA, sawB, warns)
	}
}

// ---------- F245: the table must be BOUNDED ----------

// Per-task accumulation would leak if the map were unbounded: a long-lived engine
// starts many tasks. Pin the ceiling and the eviction policy (least recently
// observed), so a live stall is not the one dropped.
func TestGateTaskTableIsBounded(t *testing.T) {
	rec := newRecorder()
	g := newTestGate(newTestClock(), 0, rec)
	// Fill past the ceiling.
	for i := 0; i < maxTasks+50; i++ {
		g.Observe(fmt.Sprintf("task-%03d", i), "done", 1)
	}
	if got := g.TaskCount(); got != maxTasks {
		t.Fatalf("resident tasks=%d, want the hard ceiling %d (unbounded growth = leak)", got, maxTasks)
	}
	// The most recently observed task must still be resident...
	if s := g.TaskSnapshot(fmt.Sprintf("task-%03d", maxTasks+49)); s.Completed != 1 {
		t.Fatalf("newest task was evicted (stats=%s); eviction took the wrong end", s)
	}
	// ...and the earliest ones must have been evicted.
	if s := g.TaskSnapshot("task-000"); s.Completed != 0 {
		t.Fatalf("oldest task still resident (stats=%s); the table is not bounding", s)
	}
}

// A LIVE stall must survive a flood of unrelated tasks: the currently-stalled
// task keeps being observed, so LRU must never pick it as the eviction victim.
func TestGateLiveStallSurvivesTaskFlood(t *testing.T) {
	rec := newRecorder()
	c := newTestClock()
	g := newTestGate(c, 0, rec)
	for i := 0; i < maxTasks*2; i++ {
		// The stalled task completes one intent per unrelated task started, so its
		// entry is always fresher than the oldest newcomer.
		g.Observe("long-stall", "exhausted", 0)
		g.Observe(fmt.Sprintf("noise-%04d", i), "done", 5)
	}
	// F250: the flood proves nothing about DURATION, so advance the clock past p90
	// and observe once more — the live-stall entry must still be resident (LRU kept
	// it) and therefore still able to report.
	c.advance(16 * time.Hour)
	g.Observe("long-stall", "exhausted", 0)
	s := g.TaskSnapshot("long-stall")
	if s.Completed != maxTasks*2+1 {
		t.Fatalf("live stalled task lost counts (stats=%s, want completed=%d); eviction dropped a live stall",
			s, maxTasks*2+1)
	}
	named := false
	for _, l := range rec.warns() {
		if strings.Contains(l, "long-stall") {
			named = true
		}
	}
	if !named {
		t.Fatal("the live stalled task never warned despite being observed past the floor")
	}
}

// ---------- F245: throttling stays PER TASK ----------

// One task's WARN cadence must not silence another's first WARN. Pre-F245 the
// single warnedAt meant: once task A warned at completion 20, task B's own
// collapse could not warn until the shared count advanced warnEveryN.
//
// F250 keeps this isolation across the new clock: each task's throttle stamp is its
// own, so B's first WARN is not deferred by A's.
func TestGateThrottleIsPerTask(t *testing.T) {
	rec := newRecorder()
	c := newTestClock()
	g := newTestGate(c, 0, rec)
	// Task A reaches the floor and warns (sets a shared warnedAt of 20, pre-F245).
	for i := 0; i < minSample; i++ {
		g.Observe("A", "exhausted", 0)
	}
	c.advance(16 * time.Hour)
	g.Observe("A", "exhausted", 0)
	firstA := len(rec.warns())
	if firstA == 0 {
		t.Fatal("task A never warned at its floor")
	}
	// Task B starts now and reaches the floor. Its FIRST warn must fire promptly,
	// because its own silence streak and throttle stamp both start at 0.
	for i := 0; i < minSample; i++ {
		g.Observe("B", "exhausted", 0)
	}
	c.advance(16 * time.Hour)
	g.Observe("B", "exhausted", 0)
	warnedB := false
	for _, l := range rec.warns() {
		if strings.Contains(l, "B") {
			warnedB = true
		}
	}
	if !warnedB {
		t.Fatalf("task B's first WARN was suppressed by task A's throttle state: %v", rec.all())
	}
}

// A PERSISTING stall must not flood the log: the first WARN has to stay findable
// in a tail, which is impossible if every later completion re-reports. Pin the
// throttle so a future edit cannot turn the gate into noise (a flooded log hides
// the signal exactly as effectively as no log).
//
// F250: the throttle is a wall-clock interval now, because the signal itself is a
// duration. 159 completions crammed into the same instant must produce ONE report,
// not fifteen — a fast task is not evidence of a longer stall.
func TestGateWarnIsThrottledWhileStallPersists(t *testing.T) {
	rec := newRecorder()
	c := newTestClock()
	g := newTestGate(c, 0, rec)
	// R266's rate: 159 completions, 0 findings — all at the same wall-clock instant.
	for i := 0; i < 159; i++ {
		g.Observe("t1", "exhausted", 0)
	}
	if got := len(rec.warns()); got != 0 {
		t.Fatalf("reported %d times before silence exceeded p90; a burst of completions is not a stall: %v", got, rec.all())
	}
	// Now push past p90: exactly one report, because the repeat throttle is 1h.
	c.advance(16 * time.Hour)
	g.Observe("t1", "exhausted", 0)
	if got := len(rec.warns()); got != 1 {
		t.Fatalf("reported %d times at first silence breach, want 1: %v", got, rec.all())
	}
	// Advancing a further 10 minutes (under the throttle) must stay silent.
	c.advance(10 * time.Minute)
	g.Observe("t1", "exhausted", 0)
	if got := len(rec.warns()); got != 1 {
		t.Fatalf("re-reported inside the %v throttle window (%d reports); the first line would be buried", gapRepeatThrottle, got)
	}
	// A full hour later it re-reports once, so a PERSISTING stall stays visible.
	c.advance(gapRepeatThrottle)
	g.Observe("t1", "exhausted", 0)
	if got := len(rec.warns()); got != 2 {
		t.Fatalf("a persisting stall did not re-report after %v (%d reports)", gapRepeatThrottle, got)
	}
}

// ---------- F245: single-task behaviour must be unchanged ----------

// With exactly one task observed, the per-task gate must reproduce the pre-F245
// numbers line for line: same ratios, same WARN cadence. This is the guard that
// the refactor did not silently change the semantics R266's baseline was built on.
func TestGateSingleTaskMatchesPreF245Behaviour(t *testing.T) {
	rec := newRecorder()
	g := New(0, rec.logf)
	// Mixed terminal states: done/exhausted/blocked/stopped, with some findings.
	seq := []struct {
		state    string
		findings int
	}{
		{"done", 0}, {"exhausted", 0}, {"blocked", 0}, {"stopped", 0},
		{"done", 3}, {"done", 0},
	}
	for i := 0; i < 20; i++ {
		e := seq[i%len(seq)]
		g.Observe("solo", e.state, e.findings)
	}
	s := g.TaskSnapshot("solo")
	if s.Completed != 20 {
		t.Fatalf("completed=%d, want 20", s.Completed)
	}
	// Independent hand-count of the same sequence.
	wantDone, wantFindings := 0, 0
	for i := 0; i < 20; i++ {
		e := seq[i%len(seq)]
		if e.state == "done" {
			wantDone++
		}
		if e.findings > 0 {
			wantFindings += e.findings
		}
	}
	if s.Done != wantDone || s.Findings != wantFindings {
		t.Fatalf("stats=%s, want done=%d findings=%d", s, wantDone, wantFindings)
	}
	// The process-wide Snapshot must agree exactly when only one task exists.
	if agg := g.Snapshot(); agg != s {
		t.Fatalf("single-task aggregate=%s, per-task=%s; they must be identical", agg, s)
	}
	// Findings are nonzero here, so no WARN is legitimate at any point.
	for _, l := range rec.warns() {
		t.Fatalf("single task with findings warned: %q", l)
	}
}

// Ratios must match R266's own arithmetic so the baseline (4.17/100) is directly
// comparable in the log.
func TestGateRatios(t *testing.T) {
	g := New(0, nil)
	g.Observe("t1", "done", 0)
	g.Observe("t1", "done", 2)
	s := g.Snapshot()
	if s.Completed != 2 || s.Done != 2 || s.Findings != 2 {
		t.Fatalf("stats=%+v, want completed=2 done=2 findings=2", s)
	}
	if got := s.FindingsPer100(); got != 100 {
		t.Fatalf("findings/100=%.2f, want 100", got)
	}
	if got := s.DonePct(); got != 100 {
		t.Fatalf("done_pct=%.1f, want 100", got)
	}
	// Empty stats must not produce NaN — a NaN in the log is unparseable.
	if z := (Stats{}); z.FindingsPer100() != 0 || z.DonePct() != 0 {
		t.Fatal("empty stats must yield 0, not NaN")
	}
}

// A terminal-but-not-done state must count in the denominator without inflating
// done_pct — this is what made the R266 stall measurable (0% done).
func TestGateExhaustedCountsCompletedNotDone(t *testing.T) {
	g := New(0, nil)
	g.Observe("t1", "done", 0)
	g.Observe("t1", "exhausted", 0)
	g.Observe("t1", "blocked", 0)
	g.Observe("t1", "stopped", 0)
	s := g.TaskSnapshot("t1")
	if s.Completed != 4 {
		t.Fatalf("completed=%d, want 4 (every terminal state counts)", s.Completed)
	}
	if s.Done != 1 {
		t.Fatalf("done=%d, want 1", s.Done)
	}
	if got := s.DonePct(); got != 25 {
		t.Fatalf("done_pct=%.1f, want 25", got)
	}
}

// Concurrency: the engine completes intents from many goroutines, now across many
// TASKS. A lost update would corrupt the very ratio this gate watches, so pin it —
// including that per-task buckets stay separated under contention.
func TestGateConcurrentObserve(t *testing.T) {
	g := New(0, nil)
	var wg sync.WaitGroup
	const perTask = 100
	for i := 0; i < perTask; i++ {
		wg.Add(2)
		go func() { defer wg.Done(); g.Observe("t1", "done", 1) }()
		go func() { defer wg.Done(); g.Observe("t2", "exhausted", 0) }()
	}
	wg.Wait()
	s1, s2 := g.TaskSnapshot("t1"), g.TaskSnapshot("t2")
	if s1.Completed != perTask || s1.Findings != perTask {
		t.Fatalf("t1 stats=%s, want completed=%d findings=%d (lost update or cross-task bleed)", s1, perTask, perTask)
	}
	if s2.Completed != perTask || s2.Findings != 0 {
		t.Fatalf("t2 stats=%s, want completed=%d findings=0 (t1's findings bled into t2)", s2, perTask)
	}
}

// A nil gate means "observation disabled" and must be a no-op rather than a
// panic: it is reachable whenever an Engine is built without a gate (tests).
func TestNilGateIsInert(t *testing.T) {
	var g *Gate
	g.Observe("t1", "done", 1)
	if s := g.Snapshot(); s.Completed != 0 {
		t.Fatalf("nil gate snapshot=%+v, want zero", s)
	}
	if s := g.TaskSnapshot("t1"); s.Completed != 0 {
		t.Fatalf("nil gate task snapshot=%+v, want zero", s)
	}
	if n := g.TaskCount(); n != 0 {
		t.Fatalf("nil gate TaskCount=%d, want 0", n)
	}
}

// ---------- F250 (R296): the threshold must match the measured distribution ----------

// R296's headline requirement: 8.5h of silence must NOT raise a first-level alert.
// Measured task-14 history has p90 = 15.09h, so 8.5h is an ordinary gap and alerting
// on it would be exactly the "阈值不合理" defect. This fails against any gate that
// keys an alert to a completion count or to a hardcoded rate.
func TestF250Gap85HourDoesNotAlert(t *testing.T) {
	rec := newRecorder()
	c := newTestClock()
	g := newTestGate(c, 0, rec)
	for i := 0; i < minSample*3; i++ {
		g.Observe("t14", "exhausted", 0)
	}
	c.advance(8*time.Hour + 30*time.Minute)
	g.Observe("t14", "exhausted", 0)
	for _, l := range rec.all() {
		if strings.Contains(l, "ALERT") {
			t.Fatalf("8.5h silence raised a first-level alert (p90=15.09h, so it must not): %q", l)
		}
		if strings.Contains(l, "WARN") {
			t.Fatalf("8.5h silence warned at all (it is below p90): %q", l)
		}
	}
}

// Between p90 and max the gate must WARN but must NOT escalate: the gap is unusual
// (10% of history is longer) yet still inside what this system has actually done.
func TestF250GapBetweenP90AndMaxWarnsOnly(t *testing.T) {
	rec := newRecorder()
	c := newTestClock()
	g := newTestGate(c, 0, rec)
	for i := 0; i < minSample; i++ {
		g.Observe("t14", "exhausted", 0)
	}
	c.advance(20 * time.Hour) // p90 (15.09h) < 20h < max (38.88h)
	g.Observe("t14", "exhausted", 0)
	warns := rec.warns()
	if len(warns) != 1 {
		t.Fatalf("want exactly 1 WARN between p90 and max, got %d: %v", len(warns), rec.all())
	}
	if strings.Contains(warns[0], "ALERT") {
		t.Fatalf("a gap inside max escalated to ALERT: %q", warns[0])
	}
	// The line must name the thresholds it compared against, or an operator cannot
	// argue with it — the exact failure mode that let 4.17 survive.
	for _, want := range []string{"p90=", "max=", "15.09", "38.88"} {
		if !strings.Contains(warns[0], want) {
			t.Fatalf("WARN does not state %q (thresholds must be attributable): %q", want, warns[0])
		}
	}
}

// Beyond max the gate MUST escalate — the "true anomaly still alerts" direction.
// If this passes silently the fix has traded a noisy gate for a blind one.
func TestF250GapBeyondMaxAlerts(t *testing.T) {
	rec := newRecorder()
	c := newTestClock()
	g := newTestGate(c, 0, rec)
	for i := 0; i < minSample; i++ {
		g.Observe("t14", "exhausted", 0)
	}
	c.advance(40 * time.Hour) // > max 38.88h
	g.Observe("t14", "exhausted", 0)
	warns := rec.warns()
	if len(warns) == 0 {
		t.Fatal("a gap beyond the historical max produced no report at all")
	}
	if !strings.Contains(warns[0], "ALERT") {
		t.Fatalf("a gap beyond max did not escalate to ALERT: %q", warns[0])
	}
	// R296 also established that findings=0 can be CORRECT (task 14's goals are
	// capacity/coverage goals). The alert must therefore describe a deviation and
	// must not assert a stall as fact.
	if strings.Contains(warns[0], "停滞") && !strings.Contains(warns[0], "不等于「停滞」") {
		t.Fatalf("ALERT asserts a stall as fact; R296 proved findings=0 can be correct: %q", warns[0])
	}
}

// A finding must reset the silence clock: that is what makes the signal "time since
// this task last produced one" rather than "time since process start".
func TestF250FindingResetsSilenceClock(t *testing.T) {
	rec := newRecorder()
	c := newTestClock()
	g := newTestGate(c, 0, rec)
	for i := 0; i < minSample; i++ {
		g.Observe("t14", "done", 0)
	}
	c.advance(20 * time.Hour) // past p90 ⇒ the next observation would warn
	// The finding lands FIRST, so the streak restarts and the gap below must be small.
	g.Observe("t14", "done", 2)
	if got := g.TaskSilence("t14"); got != 0 {
		t.Fatalf("silence after a finding = %v, want 0 (the clock must restart)", got)
	}
	if w := rec.warns(); len(w) != 0 {
		t.Fatalf("warned despite the finding that just landed: %v", w)
	}
	// One minute later the streak is still 1m — nowhere near p90 — so still silent.
	c.advance(time.Minute)
	g.Observe("t14", "exhausted", 0)
	if w := rec.warns(); len(w) != 0 {
		t.Fatalf("warned on a 1m streak; the clock did not restart at the finding: %v", w)
	}
	// Only after a fresh p90-length silence does it warn again.
	c.advance(testBaseline().GapP90 + time.Minute)
	g.Observe("t14", "exhausted", 0)
	if len(rec.warns()) == 0 {
		t.Fatal("silence past p90 with no finding did not warn")
	}
}

// The gate must be silent below the sample floor no matter how LONG the silence is:
// a task with no history cannot be judged, and a fresh process must not alarm on boot
// for a gap that predates it.
func TestF250SilenceIgnoresUnsampledTask(t *testing.T) {
	rec := newRecorder()
	c := newTestClock()
	g := newTestGate(c, 0, rec)
	g.Observe("brand-new", "exhausted", 0)
	c.advance(100 * time.Hour) // far beyond max
	g.Observe("brand-new", "exhausted", 0)
	if got := rec.warns(); len(got) != 0 {
		t.Fatalf("a task below the %d-intent floor reported on %v of silence: %v", minSample, 100*time.Hour, got)
	}
}

// The thresholds must come from the measured baseline, and an UNMEASURED baseline
// must say so instead of passing a default off as measured — the 4.17 lesson applied
// to provenance rather than to the number.
func TestF250UnmeasuredBaselineIsLabelled(t *testing.T) {
	rec := newRecorder()
	c := newTestClock()
	g := New(0, rec.logf)
	g.now = c.now
	g.baseline = func(string) Baseline {
		b := fallbackBaseline(30 * 24 * time.Hour)
		return b // Measured=false by construction
	}
	for i := 0; i < minSample; i++ {
		g.Observe("t14", "exhausted", 0)
	}
	c.advance(defaultGapP90 + time.Minute)
	g.Observe("t14", "exhausted", 0)
	warns := rec.warns()
	if len(warns) == 0 {
		t.Fatal("fallback baseline produced no report; the gate must still work without a DB")
	}
	if !strings.Contains(warns[0], "未能量测") {
		t.Fatalf("unmeasured baseline was not labelled as such: %q", warns[0])
	}
}
