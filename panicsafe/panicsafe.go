// Package panicsafe holds the single goroutine panic barrier used across the
// ARTEX backend (R218).
//
// Why it has to exist per goroutine: in Go an unrecovered panic terminates the
// whole process, regardless of which goroutine raised it. net/http recovers on
// the handler goroutine only, and a recover() registered in a parent goroutine
// can never see a panic raised on a child's stack — "go func(){ ... }()" starts
// a stack file:///dev/null as far as any caller's defers are concerned. So every
// `go` statement needs its own barrier.
//
// The barrier is deliberately not a silent `_ = recover()`:
//   - it logs the panic value AND debug.Stack() (the frames at the panic site),
//     so the logic error stays diagnosable instead of becoming a hunch;
//   - it never resumes the panicking path — the guarded goroutine (or the one
//     iteration the caller wrapped) is abandoned, so nothing continues to run
//     on state a panic interrupted;
//   - the reporting path is itself guarded: a panic while formatting/logging the
//     recovered value would otherwise escape the barrier and be process-fatal,
//     i.e. the barrier would have fixed nothing.
package panicsafe

import (
	"log"
	"runtime/debug"
)

// Recover is the deferred form of the barrier. Register it as the LAST defer in
// the goroutine's statement list so it runs FIRST (defers are LIFO): resource
// releases registered before it — wg.Done(), <-sem, unlock, close(done),
// cancel() — are unconditional in Go and still run afterwards, so putting the
// barrier innermost both catches the body panic and keeps the accounting exact.
//
//	// runs 1st on the panic path, then wg.Done
//	defer wg.Done()
//	defer panicsafe.Recover("component")
//
// It returns the recovered value (nil when nothing panicked) so a caller that
// must settle state (e.g. mark a task failed) can act on the panic.
func Recover(component string) (r any) {
	r = recover()
	if r == nil {
		return nil
	}
	report(component, r)
	return r
}

// RecoverThen is Recover plus a settle callback, for the sites that must act on the
// recovered value (clear a "running" flag, close a waiter's channel, record the
// cause, mark a task failed).
//
// It exists because `recover()` ONLY returns non-nil when it is called DIRECTLY by
// the deferred function. Both of these are silently useless:
//
//	defer func() { if r := Recover("x"); r != nil { settle(r) } }()   // recover() runs in Recover, not this func → ALWAYS nil
//	defer func() { panicsafe.Recover("x") }()                        // same: no panic caught, process dies
//
// so the settle path has to live inside the deferred function itself, which is
// exactly what RecoverThen provides (it is the deferred function). Always use
// `defer panicsafe.RecoverThen("x", fn)` — never wrap it in another closure. If
// `defer Recover("x")` is used bare, with no settle work, it is correct as-is.
func RecoverThen(component string, then func(r any)) {
	r := recover()
	if r == nil {
		return
	}
	// Report the original panic BEFORE running the settle callback (AX-13) so a
	// panic inside then(r) cannot discard the root-cause panic value and stack.
	// report() is self-guarded; the defer below catches any panic raised by then.
	report(component, r)
	if then == nil {
		return
	}
	defer func() {
		if r2 := recover(); r2 != nil {
			report(component+"-settle", r2)
		}
	}()
	then(r)
}

// Do runs fn and converts a panic inside it into a logged report instead of a
// process exit. It reports whether fn returned normally (false = it panicked).
// Use it for the body of a long-lived periodic loop, where the loop itself is
// the thing that must not die: one bad tick (a nil row, a slice index, a type
// assertion on data that arrived in an unexpected shape) should cost that tick,
// not the scheduler/GC/notifier for the rest of the process lifetime. The state
// such a loop carries across ticks is per-tick state — the next tick recomputes
// it — which is what makes continuation safe here and unsafe inside the loops
// that hold a task's live mid-write state (those abandon the goroutine instead).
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

// Go starts fn on its own goroutine behind the barrier. It exists for the
// `go someMethod()` spawn shape, where there is no closure to put a `defer` in
// and rewriting the call site into `go func(){ defer ...; someMethod() }()` is
// noise repeated at every site.
//
//	fn is a plain call, not a func value, so the guarded body cannot itself
//	start yet another unguarded goroutine by accident.
func Go(component string, fn func()) {
	go func() {
		defer Recover(component)
		fn()
	}()
}

// report logs one recovered panic with its stack. Kept separate so the barrier
// stays minimal and so the self-guard cannot swallow the caller's panic.
func report(component string, r any) {
	defer func() {
		// Last line of defence: the reporting path touches the log package and
		// an arbitrary recovered value. It must not be able to kill the process
		// that the barrier just saved.
		_ = recover()
	}()
	log.Printf("[%s] goroutine panic（已兜底：进程存活；该 goroutine 已放弃，未重跑壞状态）: %v\n%s",
		component, r, debug.Stack())
}
