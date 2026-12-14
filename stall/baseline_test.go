package stall

import (
	"context"
	"errors"
	"strings"
	"sync/atomic"
	"testing"
	"time"
)

// stubSource is a baselineSource that returns canned numbers and counts calls, so
// the measurement can be exercised with no database and the caching can be pinned.
type stubSource struct {
	raw   rawBaseline
	err   error
	calls int32
}

func (s *stubSource) measure(context.Context, time.Duration) (rawBaseline, error) {
	atomic.AddInt32(&s.calls, 1)
	if s.err != nil {
		return rawBaseline{}, s.err
	}
	return s.raw, nil
}

// measured returns the R296 production numbers, in the units the query yields.
func measuredRaw() rawBaseline {
	return rawBaseline{
		p50Hours: 1.01, p90Hours: 15.09, maxHours: 38.88,
		gaps: 44, intents: 4640, findings: 63,
	}
}

// waitBaseline waits for the async measurement to land, without sleeping blindly.
func waitBaseline(t *testing.T, c *baselineCache) Baseline {
	t.Helper()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if b := c.get(); b.Measured {
			return b
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("baseline never became measured")
	return Baseline{}
}

// The central requirement: the thresholds are DERIVED from data, not literals. If
// this passes, no hardcoded rate can creep back in unnoticed.
func TestF250BaselineIsMeasuredFromData(t *testing.T) {
	src := &stubSource{raw: measuredRaw()}
	c := newBaselineCache(src)
	c.refreshAsync()
	b := waitBaseline(t, c)

	if !b.Measured {
		t.Fatal("baseline reported Measured=false after a successful measurement")
	}
	if got := b.GapP90.Hours(); got < 15.08 || got > 15.10 {
		t.Fatalf("GapP90=%.4fh, want ~15.09h from the measured p90", got)
	}
	if got := b.GapMax.Hours(); got < 38.87 || got > 38.89 {
		t.Fatalf("GapMax=%.4fh, want ~38.88h from the measured max", got)
	}
	if b.Gaps != 44 {
		t.Fatalf("Gaps=%d, want 44", b.Gaps)
	}
	// The pooled rate is reported as CONTEXT, and it is the re-measured 1.36, not the
	// falsified 4.17. Pinning it documents that the old constant is gone.
	wantRate := 63 * 100.0 / 4640.0
	if b.PooledRate < wantRate-0.01 || b.PooledRate > wantRate+0.01 {
		t.Fatalf("PooledRate=%.2f, want %.2f (63/4640), NOT the falsified 4.17", b.PooledRate, wantRate)
	}
	// 8.5h must compare as ordinary against this measured distribution.
	if !(8*time.Hour+30*time.Minute < b.GapP90) {
		t.Fatalf("8.5h is not below the measured p90 (%.2fh); R296's requirement is unmet", b.GapP90.Hours())
	}
}

// One measurement per refresh window, not one per call: the hot path calls get() on
// every completion and must not touch the DB.
func TestF250BaselineIsCachedNotQueriedPerCall(t *testing.T) {
	src := &stubSource{raw: measuredRaw()}
	c := newBaselineCache(src)
	c.refreshAsync()
	waitBaseline(t, c)
	base := atomic.LoadInt32(&src.calls)
	if base == 0 {
		t.Fatal("no measurement happened at all")
	}
	// 1000 hot-path reads inside the refresh window must add ZERO queries.
	for i := 0; i < 1000; i++ {
		c.get()
	}
	if got := atomic.LoadInt32(&src.calls); got != base {
		t.Fatalf("%d extra queries from 1000 reads; the baseline is not cached", got-base)
	}
}

// After the refresh interval the cache re-measures exactly once, so a shifting
// distribution is picked up without a restart.
func TestF250BaselineRefreshesAfterInterval(t *testing.T) {
	src := &stubSource{raw: measuredRaw()}
	c := newBaselineCache(src)
	c.refreshAsync()
	waitBaseline(t, c)
	first := atomic.LoadInt32(&src.calls)

	// Move the clock past the refresh interval.
	c.mu.Lock()
	c.now = func() time.Time { return time.Now().Add(c.refresh + time.Minute) }
	c.mu.Unlock()

	src.raw = rawBaseline{p50Hours: 2, p90Hours: 20, maxHours: 50, gaps: 60, intents: 100, findings: 5}
	c.get()
	deadline := time.Now().Add(2 * time.Second)
	for time.Now().Before(deadline) {
		if b := c.get(); b.GapP90.Hours() > 19 {
			if got := atomic.LoadInt32(&src.calls); got != first+1 {
				t.Fatalf("%d measurements after one refresh (want exactly 1 more)", got-first)
			}
			return
		}
		time.Sleep(time.Millisecond)
	}
	t.Fatal("baseline never refreshed after the interval elapsed")
}

// A failing query must NOT silently move the thresholds and must not panic: the
// previous value survives, which is the conservative direction for an alert line.
func TestF250BaselineSurvivesQueryFailure(t *testing.T) {
	src := &stubSource{raw: measuredRaw()}
	c := newBaselineCache(src)
	c.refreshAsync()
	before := waitBaseline(t, c)

	src.err = errors.New("simulated outage")
	c.measure() // direct call: the failure path, deterministically
	after := c.get()
	if !after.Measured {
		t.Fatal("a failed re-measure discarded the previously measured baseline")
	}
	if after.GapP90 != before.GapP90 || after.GapMax != before.GapMax {
		t.Fatalf("thresholds moved on a failed query: before p90=%v max=%v, after p90=%v max=%v",
			before.GapP90, before.GapMax, after.GapP90, after.GapMax)
	}
}

// A window with too few gaps has no percentile to speak of. Reporting p90=0 would
// alert on every task instantly, so the previous value must be kept instead.
func TestF250BaselineRejectsThinSample(t *testing.T) {
	src := &stubSource{raw: measuredRaw()}
	c := newBaselineCache(src)
	c.refreshAsync()
	before := waitBaseline(t, c)

	src.raw = rawBaseline{gaps: 1, p90Hours: 0, maxHours: 0, intents: 10, findings: 1}
	c.measure()
	after := c.get()
	if after.GapP90 != before.GapP90 {
		t.Fatalf("a 1-gap window replaced the baseline (p90 %v → %v); it should have been rejected",
			before.GapP90, after.GapP90)
	}
}

// Before any measurement the gate must still have usable, HONEST thresholds: the
// measured production percentiles, explicitly flagged unmeasured.
func TestF250FallbackBaselineIsHonest(t *testing.T) {
	b := fallbackBaseline(30 * 24 * time.Hour)
	if b.Measured {
		t.Fatal("fallback baseline claims to be measured")
	}
	if b.GapP90.Hours() < 15 || b.GapP90.Hours() > 15.2 {
		t.Fatalf("fallback GapP90=%.2fh, want the measured 15.09h", b.GapP90.Hours())
	}
	if !(b.GapMax > b.GapP90) {
		t.Fatalf("fallback max (%v) must exceed p90 (%v) or ALERT is unreachable", b.GapMax, b.GapP90)
	}
}

// A max below p90 would make ALERT unreachable, so the pair must be repaired rather
// than shipped inverted.
func TestF250MaxBelowP90IsRepaired(t *testing.T) {
	src := &stubSource{raw: rawBaseline{p50Hours: 1, p90Hours: 20, maxHours: 5, gaps: 10, intents: 10, findings: 1}}
	c := newBaselineCache(src)
	c.refreshAsync()
	b := waitBaseline(t, c)
	if b.GapMax < b.GapP90 {
		t.Fatalf("max (%v) below p90 (%v) was kept; ALERT would be unreachable", b.GapMax, b.GapP90)
	}
}

// ---------- F250: per-task scope is what makes 8.5h quiet ----------

// measuredWithTasks returns a measurement whose POOLED percentiles are the tight
// ones production actually shows (p90 7.05h) while task 14 carries its own, wider
// distribution (p90 15.09h). This is the real production shape, and it is the case
// that decides whether the fix works.
func measuredWithTasks() rawBaseline {
	r := measuredRaw()
	r.p90Hours, r.maxHours = 7.05, 154.99
	r.byTask = map[int64]rawTaskGaps{
		14: {gaps: 44, p50Hours: 1.01, p90Hours: 15.09, maxHours: 38.88},
		12: {gaps: 62, p50Hours: 2, p90Hours: 17.81, maxHours: 92.91},
		9:  {gaps: 1, p50Hours: 0, p90Hours: 0, maxHours: 0}, // too thin to use
	}
	return r
}

// The decisive test: the SAME 8.5h gap must be silent for task 14 (whose own p90 is
// 15.09h) even though it is already past the pooled p90 of 7.05h. Without per-task
// scope the fix would alert at 8.5h and fail R296's requirement outright.
func TestF250PerTaskScopeKeeps85HoursQuiet(t *testing.T) {
	src := &stubSource{raw: measuredWithTasks()}
	c := newBaselineCache(src)
	c.refreshAsync()
	waitBaseline(t, c)

	task14 := c.taskBaseline(14)
	if task14.Scope != "task" {
		t.Fatalf("task 14 scope=%q, want task (it has 44 gaps of its own)", task14.Scope)
	}
	if h := task14.GapP90.Hours(); h < 15.08 || h > 15.10 {
		t.Fatalf("task 14 p90=%.2fh, want 15.09h from its own history", h)
	}
	pooled := c.get()
	if h := pooled.GapP90.Hours(); h > 7.10 {
		t.Fatalf("pooled p90=%.2fh, want the tight pooled 7.05h used as the contrast", h)
	}
	// 8.5h sits BETWEEN the two references — this is the whole point.
	if !(8*time.Hour+30*time.Minute < task14.GapP90) {
		t.Fatal("8.5h is not below task 14's own p90; the requirement cannot be met this way")
	}
	if !(8*time.Hour+30*time.Minute > pooled.GapP90) {
		t.Fatal("test premise wrong: 8.5h should be ABOVE the pooled p90, which is why scope matters")
	}
	// A task with too few gaps must fall back to pooled, and say so.
	if b := c.taskBaseline(9); b.Scope != "pooled" {
		t.Fatalf("a 1-gap task got scope=%q; it has no percentile of its own", b.Scope)
	}
	// An unknown task likewise falls back rather than inventing a reference.
	if b := c.taskBaseline(999999); b.Scope != "pooled" {
		t.Fatalf("unknown task got scope=%q, want pooled", b.Scope)
	}
}

// A task judged against POOLED history must be labelled pooled in the report, so an
// operator is never misled about which reference produced the number.
func TestF250ReportStatesScope(t *testing.T) {
	rec := newRecorder()
	c := newTestClock()
	g := New(0, rec.logf)
	g.now = c.now
	g.baseline = func(string) Baseline {
		b := testBaseline()
		b.Scope = "pooled"
		return b
	}
	for i := 0; i < minSample; i++ {
		g.Observe("t14", "exhausted", 0)
	}
	c.advance(20 * time.Hour)
	g.Observe("t14", "exhausted", 0)
	warns := rec.warns()
	if len(warns) == 0 {
		t.Fatal("no report")
	}
	if !strings.Contains(warns[0], "参考=pooled") {
		t.Fatalf("report does not state the reference scope: %q", warns[0])
	}
}
