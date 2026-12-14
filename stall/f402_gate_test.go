package stall

import (
	"strings"
	"testing"
	"time"
)

// AX-05: Once a task fires ALERT and later produces a finding (ending the
// silence streak), st.lastLevel must reset so a subsequent silence streak past
// GapP90 emits WARN again instead of being permanently suppressed.
func TestF402AX05FindingResetsAlertLatchForFutureWarn(t *testing.T) {
	rec := newRecorder()
	c := newTestClock()
	g := newTestGate(c, 0, rec)

	// Reach sample floor and enter ALERT (> GapMax 38.88h).
	for i := 0; i < minSample; i++ {
		g.Observe("t14", "exhausted", 0)
	}
	c.advance(40 * time.Hour)
	g.Observe("t14", "exhausted", 0)

	warns := rec.warns()
	if len(warns) != 1 || !strings.Contains(warns[0], "ALERT") {
		t.Fatalf("setup: expected 1 ALERT, got %v", warns)
	}

	// Progress arrives: a finding ends the streak and resets the latch.
	c.advance(time.Minute)
	g.Observe("t14", "done", 1)
	if got := len(rec.warns()); got != 1 {
		t.Fatalf("finding itself emitted a report: %v", rec.warns())
	}

	// New silence streak past GapP90 (15.09h) but below GapMax (38.88h) MUST WARN.
	c.advance(20 * time.Hour)
	g.Observe("t14", "exhausted", 0)

	warns = rec.warns()
	if len(warns) != 2 {
		t.Fatalf("AX-05 regression: WARN suppressed after prior ALERT + finding recovery; got %v", warns)
	}
	if !strings.Contains(warns[1], "WARN") || strings.Contains(warns[1], "ALERT") {
		t.Fatalf("expected WARN after recovery, got %q", warns[1])
	}

	// Repeat throttle still applies inside gapRepeatThrottle (1h).
	c.advance(10 * time.Minute)
	g.Observe("t14", "exhausted", 0)
	if got := len(rec.warns()); got != 2 {
		t.Fatalf("re-reported inside throttle window: got %d reports", got)
	}

	// After 1h, persisting WARN repeats once.
	c.advance(gapRepeatThrottle)
	g.Observe("t14", "exhausted", 0)
	if got := len(rec.warns()); got != 3 {
		t.Fatalf("persisting WARN did not repeat after %v: got %d", gapRepeatThrottle, got)
	}
}

// AX-05: If a refreshed baseline widens GapMax so the current silence drops
// from levelAlert to levelWarn, st.lastLevel must lower to levelWarn so WARN
// repeats and later re-escalation to ALERT still fire.
func TestF402AX05BaselineWideningLowersLastLevel(t *testing.T) {
	rec := newRecorder()
	c := newTestClock()
	base := testBaseline() // GapP90=15.09h, GapMax=38.88h
	g := New(0, rec.logf)
	g.now = c.now
	g.baseline = func(string) Baseline { return base }

	for i := 0; i < minSample; i++ {
		g.Observe("t14", "exhausted", 0)
	}
	c.advance(40 * time.Hour)
	g.Observe("t14", "exhausted", 0)
	if got := rec.warns(); len(got) != 1 || !strings.Contains(got[0], "ALERT") {
		t.Fatalf("setup: expected 1 ALERT, got %v", got)
	}

	// Baseline refreshes and widens GapMax above current 40h silence -> levelWarn.
	base.GapMax = hours(50)

	// Inside gapRepeatThrottle: lowers lastLevel to levelWarn without spamming.
	c.advance(10 * time.Minute)
	g.Observe("t14", "exhausted", 0)
	if got := len(rec.warns()); got != 1 {
		t.Fatalf("spammed inside repeat throttle after baseline widened: %v", rec.warns())
	}

	// Once gapRepeatThrottle has elapsed since the ALERT, WARN must fire.
	c.advance(gapRepeatThrottle)
	g.Observe("t14", "exhausted", 0)
	warns := rec.warns()
	if len(warns) != 2 || !strings.Contains(warns[1], "WARN") {
		t.Fatalf("AX-05 regression: WARN stayed silenced after baseline lowered level; got %v", warns)
	}

	// Crossing the new widened GapMax (50h) must escalate to ALERT immediately.
	c.advance(10 * time.Hour)
	g.Observe("t14", "exhausted", 0)
	warns = rec.warns()
	if len(warns) != 3 || !strings.Contains(warns[2], "ALERT") {
		t.Fatalf("did not escalate to ALERT past widened GapMax; got %v", warns)
	}
}
