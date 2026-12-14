// Package safego holds the goroutine panic barrier for the norma module (R218).
//
// An unrecovered panic in ANY goroutine is process-fatal in Go, and a recover()
// registered on a caller's stack can never see a panic raised in a child
// goroutine's frames. norma starts long-lived goroutines (MCP read loops, shell
// session readers, task watchers, the streaming tool executor, subagent fan-out)
// whose panic therefore used to kill the whole host process — the ARTEX backend
// and every task in it.
//
// Every barrier here does three things, never fewer:
//   - logs the panic value plus debug.Stack();
//   - leaves the guarded goroutine (or guarded iteration) abandoned rather than
//     resuming work on state a panic interrupted;
//   - keeps the guarded code's own cleanup running, because callers register
//     their releases (wg.Done, wg accounting, channel close, semaphore release)
//     as defers BEFORE the barrier, so LIFO order runs the barrier first and the
//     releases afterwards, unconditionally.
package safego

import (
	"log"
	"runtime/debug"
)

// Recover is the deferred form of the barrier and returns the recovered value
// (nil when nothing panicked) so a caller can settle state it owns — a task's
// done channel, a tracked tool's status — before the goroutine exits.
//
// Register it LAST among the defers in the goroutine body.
func Recover(component string) (r any) {
	r = recover()
	if r == nil {
		return nil
	}
	report(component, r)
	return r
}

// RecoverThen is Recover plus a settle callback, for sites that must act on the
// recovered value (close a done channel, record a tracked tool's error status).
//
// It exists because `recover()` only returns non-nil when called DIRECTLY by the
// deferred function: `defer func() { if r := Recover("x"); r != nil { ... } }()`
// always sees nil and catches nothing. This type IS the deferred function, so the
// settle work belongs here. Use `defer safego.RecoverThen("x", fn)`.
func RecoverThen(component string, then func(r any)) {
	r := recover()
	if r == nil {
		return
	}
	defer func() {
		if r2 := recover(); r2 != nil {
			report(component+"-settle", r2)
		}
	}()
	if then != nil {
		then(r)
	}
	report(component, r)
}

// Do runs fn and turns a panic inside it into a logged report instead of a
// process exit, reporting whether fn returned normally. Use it for one iteration
// of a periodic loop: the loop must survive a bad iteration, and the state it
// carries across iterations is recomputed each time.
func Do(component string, fn func()) (ok bool) {
	ok = true
	func() {
		defer func() {
			if r := recover(); r != nil {
				ok = false
				report(component, r)
			}
		}()
		fn()
	}()
	return ok
}

// Go starts fn on its own goroutine behind the barrier, for the `go method()`
// spawn shape where there is no closure to hang a defer on.
func Go(component string, fn func()) {
	go func() {
		defer Recover(component)
		fn()
	}()
}

// report logs one recovered panic with its stack. The reporting path is itself
// guarded: a panic while formatting/logging the recovered value would escape the
// barrier and be process-fatal, i.e. the barrier would have saved nothing.
func report(component string, r any) {
	defer func() { _ = recover() }()
	log.Printf("[%s] goroutine panic（已兜底：进程存活；该 goroutine 已放弃，未重跑坏状态）: %v\n%s",
		component, r, debug.Stack())
}