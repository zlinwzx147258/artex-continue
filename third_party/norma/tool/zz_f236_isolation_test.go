package tool

// F236: the ripgrep backend is resolved through a process-wide sync.Once, so the
// FIRST test to look at it decides the backend for every test after it. F234's
// assertions are written against both backends, and `go test -run 'TestF234'`
// passed while `-run 'F234|F233|Grep|Glob'` failed — the classic shape of an
// ordering defect rather than an implementation defect.
//
// Two separate leaks made that possible, and both are fixed here without
// changing production behaviour:
//
//  1. `rgOnce` caches the resolution for the life of the test binary. A test that
//     ran while rg was unreachable leaves "" behind, and a later test that needs
//     rg can never see it (and vice versa). resetRipgrepForTest forgets the
//     cached value; tests that care about the backend call it before asserting.
//  2. resolveRipgrep falls through to `npm install -g @vscode/ripgrep` when rg is
//     missing and NORMA_RIPGREP_NO_INSTALL is unset. That is a legitimate
//     production convenience, but from a test binary it is a side effect on the
//     developer's global npm tree — and on a machine with npm on PATH and no rg
//     it runs for real. TestMain pins the variable so no test can reach it.
//
// The hook lives in this test file, not in ripgrep.go, so adding it does not
// touch the production resolution path (F237 is editing that file).

import (
	"os"
	"path/filepath"
	"runtime"
	"sync"
	"testing"
)

// resetRipgrepPathForTest forgets the process-wide ripgrep resolution so the
// next RipgrepPath call resolves again. Production resolves once by design;
// tests need to be able to ask the same question twice under different
// environments. Same package, so it does not widen the exported API.
func resetRipgrepPathForTest() {
	rgOnce = sync.Once{}
	rgResolved = ""
}

// TestMain pins the ripgrep environment for the whole test binary.
//
// NORMA_RIPGREP_NO_INSTALL=1 keeps every test on the "use an existing rg, never
// install" branch: a test run must never mutate the global npm tree. It is set
// here rather than per-test because any test that calls Grep without setting it
// would otherwise reach installRipgrepViaNpm.
func TestMain(m *testing.M) {
	os.Setenv("NORMA_RIPGREP_NO_INSTALL", "1")
	resetRipgrepPathForTest()
	code := m.Run()
	os.Exit(code)
}

// f236FakeRg writes a fake rg executable into dir and returns dir. It is never
// executed by this test — resolution only has to be able to find the name.
func f236FakeRg(t *testing.T) string {
	t.Helper()
	dir := t.TempDir()
	name := "rg"
	if runtime.GOOS == "windows" {
		name = "rg.cmd"
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte("@exit /b 1\n"), 0o755); err != nil {
		t.Fatalf("write fake rg: %v", err)
	}
	return dir
}

// TestF236RipgrepResolutionIsNotFrozen pins the defect and its fix in one place.
//
// The first half asserts the process-wide cache really does survive an
// environment change — that is the F236 defect, stated as an executable fact so
// this test fails loudly if the caching model ever changes. The second half
// asserts resetRipgrepPathForTest is enough to re-resolve, which is what lets an
// rg-dependent test run in any order.
func TestF236RipgrepResolutionIsNotFrozen(t *testing.T) {
	t.Setenv("NORMA_RIPGREP_NO_INSTALL", "1") // belt and braces: TestMain already set it
	t.Setenv("NORMA_DISABLE_RIPGREP", "")     // "" = not disabled; RipgrepPath tests for non-empty
	t.Cleanup(resetRipgrepPathForTest)

	// Stage 1: resolve while rg cannot be found, and cache the "absent" answer.
	t.Setenv("PATH", t.TempDir())
	resetRipgrepPathForTest()
	if got := RipgrepPath(); got != "" {
		t.Fatalf("expected the Go fallback with an empty PATH, got %q", got)
	}

	// Stage 2: a later test makes rg reachable. The cached "" must still win —
	// this is exactly why an rg test could not run after a Go-walk test.
	rgDir := f236FakeRg(t)
	t.Setenv("PATH", rgDir)
	if got := RipgrepPath(); got != "" {
		t.Fatalf("the process-wide cache re-resolved on its own (got %q); "+
			"F236 relies on the cache being explicit, so re-check this test", got)
	}

	// Stage 3: with the cache forgotten, the same call sees the new environment.
	resetRipgrepPathForTest()
	if got := RipgrepPath(); got == "" {
		t.Fatalf("RED: still cached after resetRipgrepPathForTest, so tests "+
			"cannot choose a backend (rg is present in %s)", rgDir)
	}

	// Stage 4: the reverse direction, because the leak is symmetric — a test
	// that warmed rg must not hand a resolved path to a test that needs Go.
	resetRipgrepPathForTest()
	t.Setenv("PATH", t.TempDir())
	if got := RipgrepPath(); got != "" {
		t.Fatalf("RED: a warm resolution leaked into an rg-free environment (%q)", got)
	}
}

// TestF236DisableEnvSurvivesCache proves the env kill switch is not subject to
// the cache at all: NORMA_DISABLE_RIPGREP is checked before the Once body, so a
// warm resolution cannot override it. The Go-walk tests rely on that.
func TestF236DisableEnvSurvivesCache(t *testing.T) {
	t.Setenv("NORMA_RIPGREP_NO_INSTALL", "1")
	t.Cleanup(resetRipgrepPathForTest)

	// Warm the cache with rg reachable, so a stale non-empty value is present.
	t.Setenv("PATH", f236FakeRg(t))
	t.Setenv("NORMA_DISABLE_RIPGREP", "")
	resetRipgrepPathForTest()
	if got := RipgrepPath(); got == "" {
		t.Fatalf("expected the fake rg to resolve")
	}

	// Now disable rg. The cached path must NOT be returned, or every Go-walk
	// assertion in the package would silently run the rg backend instead.
	t.Setenv("NORMA_DISABLE_RIPGREP", "1")
	if got := RipgrepPath(); got != "" {
		t.Fatalf("RED: NORMA_DISABLE_RIPGREP ignored once the path was cached (%q)", got)
	}
}
