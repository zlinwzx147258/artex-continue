package panicsafe

import (
	"bytes"
	"fmt"
	"go/ast"
	"go/parser"
	"go/token"
	"log"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"
)

// logSink captures the standard logger's output. The barriers log through the
// standard logger on purpose (that is where the process's other diagnostics go),
// so a test asserts the panic was REPORTED — not silently swallowed — by reading it.
type logSink struct {
	mu  sync.Mutex
	buf bytes.Buffer
	got chan struct{} // closed on the first write, so tests never need a sleep
}

func newLogSink() *logSink { return &logSink{got: make(chan struct{})} }

func (l *logSink) Write(p []byte) (int, error) {
	l.mu.Lock()
	n, err := l.buf.Write(p)
	l.mu.Unlock()
	select {
	case <-l.got:
	default:
		close(l.got)
	}
	return n, err
}

func (l *logSink) String() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.buf.String()
}

// captureLog redirects the standard logger for the duration of fn and returns the
// sink. The redirect is released when fn returns, so a test that waits for a
// SPAWNED goroutine to log must do the waiting INSIDE fn (see the "<-sink.got inside
// the closure" pattern below) — otherwise the redirect is already gone and the
// write goes to the real stderr.
func captureLog(t *testing.T, fn func()) *logSink {
	t.Helper()
	sink := newLogSink()
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(sink)
	log.SetFlags(0)
	defer func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	}()
	fn()
	return sink
}

// SCENARIO ① of the R218 red/green proof: a panic raised on a SPAWNED goroutine
// does not kill the process, and it is logged WITH a stack — not swallowed.
//
// This is the property the whole change exists for: in Go an unrecovered panic on
// any goroutine terminates the program, so if Go() failed to recover this test
// would not merely fail — the test binary would die with the panic.
func TestGoSurvivesPanicOnSpawnedGoroutine(t *testing.T) {
	sink := newLogSink()
	prevOut, prevFlags := log.Writer(), log.Flags()
	log.SetOutput(sink)
	log.SetFlags(0)
	defer func() {
		log.SetOutput(prevOut)
		log.SetFlags(prevFlags)
	}()

	Go("test-component", func() {
		panic("boom-from-child-goroutine")
	})
	// The spawned goroutine holds its own stack, so its report races this frame. Wait
	// for it while the redirect is installed; a timeout turns a broken barrier into a
	// failure instead of a hung suite.
	select {
	case <-sink.got:
	case <-time.After(5 * time.Second):
		t.Fatal("guarded goroutine never logged its panic (barrier did not run)")
	}
	out := sink.String()
	if !strings.Contains(out, "boom-from-child-goroutine") {
		t.Fatalf("panic value was not logged; got %q", out)
	}
	if !strings.Contains(out, ".go:") {
		t.Fatalf("log line carries no stack trace (a stack has .go: frames); got %q", out)
	}
	if !strings.Contains(out, "test-component") {
		t.Fatalf("log line does not name the component; got %q", out)
	}
}

// SCENARIO ②: defer ordering. The barrier must run BEFORE the caller's releases so
// that cleanup (WaitGroup accounting, an unlock) still happens on the panic path.
// This mirrors the register order used at every real site: releases first, barrier
// last.
func TestGoReleasesStillRunOnPanicPath(t *testing.T) {
	var wg sync.WaitGroup
	var mu sync.Mutex
	locked := false
	released := make(chan struct{})

	wg.Add(1)
	done := make(chan struct{})
	captureLog(t, func() {
		Go("ordering", func() {
			// Registered FIRST → runs LAST (LIFO), i.e. after the barrier recovered.
			defer wg.Done()
			defer func() { mu.Unlock(); locked = false; close(released) }()
			mu.Lock()
			locked = true
			panic("panic-while-holding-lock")
		})
		<-released
		close(done)
	})
	// If the release defers did not run, this Wait would block forever and the test
	// would time out instead of failing — exactly the deadlock the ordering prevents.
	wg.Wait()
	<-done
	if locked {
		t.Fatal("mutex was left locked on the panic path (deadlock in production)")
	}
	// The mutex must actually be re-acquirable: a leaked lock shows up here.
	acquired := make(chan struct{})
	go func() { mu.Lock(); mu.Unlock(); close(acquired) }()
	<-acquired
}

// SCENARIO ③: the normal path is unchanged — no panic means no extra log line and
// Do reports success, so callers that branch on it keep their old behaviour.
func TestDoLeavesNormalPathUnchanged(t *testing.T) {
	ran := 0
	sink := captureLog(t, func() {
		if ok := Do("normal", func() { ran++ }); !ok {
			t.Errorf("Do reported a panic for a clean function")
		}
	})
	if ran != 1 {
		t.Fatalf("guarded function ran %d times, want 1", ran)
	}
	if out := sink.String(); out != "" {
		t.Fatalf("normal path wrote to the log: %q", out)
	}
}

// Do must contain the panic to the guarded call and let the LOOP continue, which is
// what keeps a periodic service (scheduler, notifier, disk monitor, evidence GC)
// alive across one bad tick.
func TestDoKeepsLoopAliveAcrossBadIteration(t *testing.T) {
	var ticks, panicked int
	sink := captureLog(t, func() {
		for i := 0; i < 5; i++ {
			if ok := Do("loop", func() {
				ticks++
				if i == 2 {
					panic("bad-tick")
				}
			}); !ok {
				panicked++
			}
		}
	})
	if ticks != 5 {
		t.Fatalf("loop stopped early: %d/5 iterations ran", ticks)
	}
	if panicked != 1 {
		t.Fatalf("panicked=%d, want exactly 1", panicked)
	}
	if !strings.Contains(sink.String(), "bad-tick") {
		t.Fatalf("panic not logged; got %q", sink.String())
	}
}

// The two CORRECT call shapes, pinned. recover() only returns non-nil when the
// DEFERRED FUNCTION calls it directly, so these are the only forms that work:
//
//	defer RecoverThen("x", func(r any) { ... })   // settle + report
//	defer Recover("x")                            // report only
func TestRecoverCallShapesWork(t *testing.T) {
	t.Run("RecoverThen settles and reports", func(t *testing.T) {
		var got any
		sink := captureLog(t, func() {
			func() {
				defer RecoverThen("rthen", func(r any) { got = r })
				panic("r-then-panic")
			}()
		})
		if got == nil {
			t.Fatal("RecoverThen settle callback did not receive the panic value")
		}
		if !strings.Contains(sink.String(), "r-then-panic") {
			t.Fatalf("panic not logged; got %q", sink.String())
		}
	})
	t.Run("bare defer Recover catches the panic", func(t *testing.T) {
		sink := captureLog(t, func() {
			func() {
				defer Recover("bare")
				panic("bare-panic")
			}()
		})
		if !strings.Contains(sink.String(), "bare-panic") {
			t.Fatalf("bare defer Recover caught nothing; got %q", sink.String())
		}
	})
}

// Recover returns nil when no panic is in progress, so the bare-defer form is a
// no-op on the normal path (no log noise, no behaviour change).
func TestRecoverIsNilWithoutPanic(t *testing.T) {
	if r := Recover("quiet"); r != nil {
		t.Fatalf("Recover returned %v with no panic in progress", r)
	}
}

// REGRESSION GUARD for the exact bug this change shipped and then fixed: wrapping
// Recover in another closure. `recover()` then runs in the wrong frame, returns nil,
// and the barrier silently protects nothing — the process dies exactly as before.
//
// A behavioural test cannot catch it (the broken form kills the test binary), so
// this asserts it structurally over the real source tree.
//
// R224/F225: THIS GUARD USED TO BE A LINE REGEX
//
//	func\(\s*\)\s*\{[^\n}]*(panicsafe|safego)\.Recover\(
//
// whose `[^\n}]*` cannot cross a newline. Injecting the multi-line form —
//
//	defer func() {
//	    if r := panicsafe.Recover("x"); r != nil { ... }
//	}()
//
// left it green (R224 measured EXIT=0) — the guard was blind to exactly the shape
// R218 shipped and then fixed 7 times. The regex also needed a "//"-prefix hack to
// skip the shape as documented in comments (so it treated indented/inline comments
// inconsistently) and could only ever see one line. An AST makes none of those
// mistakes: comments are not nodes, line breaks are irrelevant, nesting is explicit.
//
// The invariant, stated once: Recover must BE the deferred function, never be
// called from inside one. So the guard walks every DeferStmt whose deferred call is
// a FUNC LITERAL, and reports every panicsafe/safego Recover|RecoverThen call found
// anywhere inside that literal's body (multi-line, nested, any indentation).
func TestNoWrappedRecoverCallSites(t *testing.T) {
	offenders := wrappedRecoverOffenders(t, moduleRoot(t))
	if len(offenders) > 0 {
		t.Fatalf("a recover() called from inside a deferred closure catches nothing (returns nil):\n  %s",
			strings.Join(offenders, "\n  "))
	}
}

// wrappedRecoverOffenders returns "file:line: shape" for every barrier call made
// from inside a deferred func literal anywhere under root.
//
// The walk lives in one unexported function so the guard and its own red/green
// (TestGuardDetectsMultilineWrappedRecover) share the implementation: a self-test
// that re-implemented the matcher could pass while the guard stayed wrong.
func wrappedRecoverOffenders(t *testing.T, root string) []string {
	t.Helper()
	var offenders []string
	fset := token.NewFileSet()
	err := filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err != nil {
			return nil // unreadable subtree: not this test's failure to report
		}
		if d.IsDir() {
			switch d.Name() {
			case "data", "node_modules", ".git", "dist":
				return filepath.SkipDir
			}
			return nil
		}
		// Test files are scanned too: the broken shape is as wrong in a test as in
		// production, and a copy of a wrong call site is still a wrong call site.
		if !strings.HasSuffix(path, ".go") {
			return nil
		}
		src, rerr := os.ReadFile(path)
		if rerr != nil {
			return nil
		}
		// Parse WITHOUT comments: the broken shape is described in comments in
		// panicsafe.go, safego.go, this file and several call sites. Comments are
		// not nodes, so no "//"-prefix heuristic is needed.
		f, perr := parser.ParseFile(fset, path, src, 0)
		if perr != nil {
			// A file that does not parse is a build failure, not a guard finding;
			// failing here would turn every mid-edit tree red for the wrong reason.
			return nil
		}
		rel, _ := filepath.Rel(root, path)
		offenders = append(offenders, wrappedRecoverInFile(fset, f, rel)...)
		return nil
	})
	if err != nil {
		t.Fatalf("walk %s: %v", root, err)
	}
	return offenders
}

// wrappedRecoverInFile is the per-file half, split out so the self-test can run it
// over synthetic source without touching the real tree.
func wrappedRecoverInFile(fset *token.FileSet, f *ast.File, rel string) []string {
	var out []string
	ast.Inspect(f, func(n ast.Node) bool {
		ds, ok := n.(*ast.DeferStmt)
		if !ok {
			return true
		}
		lit, ok := ds.Call.Fun.(*ast.FuncLit)
		if !ok {
			// `defer Recover("x")`, `defer RecoverThen(...)`, `defer wg.Done()`: the
			// correct bare forms and unrelated releases. Nothing to check.
			return true
		}
		// The deferred node is a closure — walk its WHOLE body at every depth, so
		// nesting (`defer func(){ func(){ Recover(...) }() }()`) is caught too.
		ast.Inspect(lit.Body, func(c ast.Node) bool {
			call, ok := c.(*ast.CallExpr)
			if !ok {
				return true
			}
			if name, ok := barrierCalleeName(call); ok {
				p := fset.Position(call.Pos())
				out = append(out, fmt.Sprintf("%s:%d: %s(...) called from inside a deferred closure", rel, p.Line, name))
			}
			return true
		})
		return true
	})
	return out
}

// barrierCalleeName reports the barrier function a call invokes, as written in
// source: "panicsafe.Recover", "safego.RecoverThen", or the bare in-package
// "Recover". Only these are wrong inside a deferred closure.
//
// Deliberately NOT included:
//   - panicsafe.Do / panicsafe.Go / safego.Do / safego.Go — they install their own
//     barrier on the frame/goroutine they own, so calling them from a deferred
//     closure is correct;
//   - a raw recover() — the engine's own barriers (server/engine.go recoverTaskPanic,
//     agent/compaction.go) are legitimate non-panicsafe implementations, and
//     flagging raw recover would ban the barrier itself.
func barrierCalleeName(call *ast.CallExpr) (string, bool) {
	switch fn := call.Fun.(type) {
	case *ast.SelectorExpr:
		x, ok := fn.X.(*ast.Ident)
		if !ok {
			return "", false
		}
		if x.Name != "panicsafe" && x.Name != "safego" {
			return "", false
		}
		switch fn.Sel.Name {
		case "Recover", "RecoverThen":
			return x.Name + "." + fn.Sel.Name, true
		}
	case *ast.Ident:
		switch fn.Name {
		case "Recover", "RecoverThen": // bare, inside the barrier packages themselves
			return fn.Name, true
		}
	}
	return "", false
}

// TestGuardDetectsMultilineWrappedRecover is the guard's OWN red/green, kept in the
// suite so the guard can never silently regress to a line-shaped matcher again.
// Both maps are parsed from strings, so each case costs no fixture file and the
// shape is stated headline-first.
func TestGuardDetectsMultilineWrappedRecover(t *testing.T) {
	bad := map[string]string{
		"single line": `package p
func f() { defer func() { if r := panicsafe.Recover("x"); r != nil { _ = r } }() }`,
		// THE R218 SHAPE: `[^\n}]*` stopped at the first newline and missed it.
		"multi line": `package p
func f() {
	defer func() {
		if r := panicsafe.Recover("x"); r != nil {
			_ = r
		}
	}()
}`,
		"recoverThen multi line": `package p
func f() {
	defer func() {
		panicsafe.RecoverThen("x", func(any) {
		})
	}()
}`,
		"nested closure": `package p
func f() {
	defer func() {
		func() {
			_ = safego.Recover("x")
		}()
	}()
}`,
		"bare in-package": `package panicsafe
func f() {
	defer func() {
		_ = Recover("x")
	}()
}`,
	}
	for name, src := range bad {
		t.Run("red/"+name, func(t *testing.T) {
			fset, f := parseSynthetic(t, "bad.go", src)
			if got := wrappedRecoverInFile(fset, f, "bad.go"); len(got) == 0 {
				t.Fatalf("guard did not flag the wrapped barrier:\n%s", src)
			}
		})
	}

	good := map[string]string{
		"bare defer Recover": `package panicsafe
func f() { defer Recover("x") }`,
		"bare defer RecoverThen": `package p
func f() { defer panicsafe.RecoverThen("x", func(any) {}) }`,
		// An immediately-invoked func() with the barrier as ITS OWN defer is the
		// documented "guard one iteration" form: Recover really IS the deferred
		// function there, so it works and must not be reported.
		"immediately invoked iteration guard": `package p
func f() {
	func() {
		defer panicsafe.Recover("x")
		work()
	}()
}`,
		// Do/Go install their own barrier on the frame/goroutine they own.
		"deferred Do is fine": `package p
func f() {
	defer func() {
		panicsafe.Do("requeue", func() {})
	}()
}`,
		"barrier in a comment is not code": `package p
// defer func() { panicsafe.Recover("x") }() is the BROKEN shape.
func f() {}`,
	}
	for name, src := range good {
		t.Run("green/"+name, func(t *testing.T) {
			fset, f := parseSynthetic(t, "good.go", src)
			if got := wrappedRecoverInFile(fset, f, "good.go"); len(got) != 0 {
				t.Fatalf("guard flagged a CORRECT shape %q: %v", name, got)
			}
		})
	}
}

// parseSynthetic parses a test fixture, failing the TEST (not the guard) when the
// fixture itself is malformed — otherwise a typo in a fixture would look like a
// guard finding.
func parseSynthetic(t *testing.T, name, src string) (*token.FileSet, *ast.File) {
	t.Helper()
	fset := token.NewFileSet()
	f, err := parser.ParseFile(fset, name, src, 0)
	if err != nil {
		t.Fatalf("fixture does not parse (%s): %v", name, err)
	}
	return fset, f
}

// moduleRoot walks up from the test's working directory to the directory holding
// go.mod, so the structural guard works regardless of where `go test` was invoked.
func moduleRoot(t *testing.T) string {
	t.Helper()
	dir, err := os.Getwd()
	if err != nil {
		t.Fatalf("getwd: %v", err)
	}
	for {
		if _, err := os.Stat(filepath.Join(dir, "go.mod")); err == nil {
			return dir
		}
		parent := filepath.Dir(dir)
		if parent == dir {
			t.Fatal("no go.mod found above the test working directory")
		}
		dir = parent
	}
}
