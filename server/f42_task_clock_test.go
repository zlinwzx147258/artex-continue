package server

import (
	"context"
	"testing"
	"time"
)

// The final (coordinator-driven) planner round must NOT inherit the already-expired
// task deadline. agent.clampMaxDuration floors a non-positive remainder to 1s, so
// attaching the expired deadline gave the last goal-judgement round a one-second
// wall-clock budget — it was aborted before it could report met=true and a task that
// had actually completed was persisted as status=timeout (OCR 缺陷 69).
func TestFinalPlannerRoundCarriesNoExpiredDeadline(t *testing.T) {
	deadline := time.Now().Add(-time.Minute).Unix()
	tc := taskClockFor(true, deadline)
	if tc.DeadlineUnix != 0 {
		t.Fatalf("final round must not carry a deadline, got DeadlineUnix=%d", tc.DeadlineUnix)
	}
	if !tc.Final {
		t.Fatal("final round must stay marked Final so the task-timeout wrap-up wording is injected")
	}
	// The non-final path keeps its absolute deadline: live runs must still clamp to it.
	if live := taskClockFor(false, deadline); live.DeadlineUnix != deadline || live.Final {
		t.Fatalf("non-final round clock changed: %+v", live)
	}
}

// clockCtx must still layer a clock onto the final round (that is how the wrap-up
// wording reaches the planner) while leaving deadline-less non-final runs untouched.
func TestClockCtxLayersFinalClockAndSkipsUntimedRuns(t *testing.T) {
	e := NewEngine(nil)
	task := &Task{ID: "42", TimeoutSeconds: 60}
	expired := time.Now().Add(-time.Second).Unix()
	e.deadline.Store(task.ID, expired)

	// The expired deadline is unreachable from the returned value, so identity is the
	// observable: a layered clock yields a derived context, a skipped one returns base.
	if got := e.clockCtx(context.Background(), task, true); got == context.Background() {
		t.Fatal("final round must still carry a TaskClock (Final drives the task-timeout wording)")
	}
	if got := e.clockCtx(context.Background(), task, false); got == context.Background() {
		t.Fatal("a task with a live deadline must still get a clamped clock")
	}
	base := context.Background()
	if got := e.clockCtx(base, &Task{ID: "43"}, false); got != base {
		t.Fatal("a task without a timeout must keep the base context unchanged")
	}
}
