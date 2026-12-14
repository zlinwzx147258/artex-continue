package llm

// F228 追加1 (R235) · the stall watchdog goroutine must be behind a panic barrier,
// and `done` must be closed UNCONDITIONALLY.
//
// THE DEFECT. `go w.run()` was the one norma spawn without a barrier (R235: 29
// spawns, 28 guarded, this was the 29th). An unrecovered panic in any goroutine is
// process-fatal in Go, and this goroutine is one-per-logical-call, so a panic here
// would kill the whole host — every task in it — rather than one call.
//
// THE SUBTLETY THAT MAKES THE FIX NON-OBVIOUS. Routing the spawn through
// safego.Go("…", w.run) is not enough on its own: safego recovers the panic and
// returns NORMALLY, so a `defer close(w.done)` inside run() is skipped on the
// panic path (the panic unwinds run's own frame before safego's recover sees it).
// Any waiter on w.done would then block forever on a goroutine that is already
// dead. That is why the close lives on the spawn frame, OUTSIDE the barrier.
//
// HOW PANIC IS INJECTED. run() itself has no panic-able input, so the test needs a
// seam. panicHook is that seam: nil in production (zero cost), set by this test to
// raise inside the guarded frame. Without it the property could only be asserted by
// editing source, which is not a test.

import (
	"sync/atomic"
	"testing"
	"time"
)

// TestF228WatchdogPanicKeepsProcessAliveAndClosesDone is the red/green for 追加1.
//
// RED (before the fix): the goroutine had no recover, so the panic would terminate
// the test process (go test reports a crash, not a failure) — and even a manually
// added recover inside run() would have left w.done unclosed, hanging the waiter.
//
// GREEN: the process survives, done closes, and the waiter observes it.
func TestF228WatchdogPanicKeepsProcessAliveAndClosesDone(t *testing.T) {
	var raised atomic.Bool
	watchdogPanicHook = func() {
		if raised.CompareAndSwap(false, true) {
			panic("f228 injected watchdog panic")
		}
	}
	t.Cleanup(func() { watchdogPanicHook = nil })

	w := newStallWatchdog(func(error) {}, Timeouts{FirstByte: 2 * time.Second, Idle: time.Second})

	// The goroutine must report exit even though it panicked.
	select {
	case <-w.done:
	case <-time.After(5 * time.Second):
		t.Fatal("done was NOT closed after the goroutine panicked — every waiter on it would block forever")
	}
	if !raised.Load() {
		t.Fatal("the injection hook never ran, so this test proved nothing")
	}

	// Reaching here at all is the process-survival assertion: an unrecovered panic
	// in that goroutine would have killed the test binary.

	// The barrier must be idempotent w.r.t. later teardown: close() must not panic
	// against an already-exited goroutine.
	w.close()

	// And a NORMAL watchdog must still work after one panicked (no global damage).
	w2 := newStallWatchdog(func(error) {}, Timeouts{FirstByte: 2 * time.Second})
	w2.progress(StreamEvent{Type: SETextDelta, Text: "x"})
	w2.close()
	select {
	case <-w2.done:
	case <-time.After(2 * time.Second):
		t.Fatal("a normal watchdog stopped exiting after a sibling panicked")
	}
}

// The close must happen exactly ONCE. Closing in both the spawn frame and run()
// would panic on the double close, so this pins the single-owner property.
func TestF228WatchdogDoneClosedExactlyOnce(t *testing.T) {
	w := newStallWatchdog(func(error) {}, Timeouts{FirstByte: 2 * time.Second})
	w.close()
	select {
	case <-w.done:
	case <-time.After(2 * time.Second):
		t.Fatal("done not closed on the clean path")
	}
	// A second close() is already guarded by sync.Once in close(); the risk this
	// test exists for is a duplicate close(w.done) elsewhere, which would have
	// panicked the goroutine above and left done... closed, hiding the bug. So the
	// real assertion is that the suite reaches here without a "close of closed
	// channel" panic having killed the process.
	w.close()
	select {
	case <-w.done:
	case <-time.After(time.Second):
		t.Fatal("done must stay closed")
	}
}
