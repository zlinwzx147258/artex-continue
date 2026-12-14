package tool

// F272/R323: EnsureRipgrep had zero production call sites, and resolution itself
// could be defeated by a single malformed PATH segment.
//
// R323's finding ("new unwired item") was accurate about the symbol but its
// implied conclusion ("so rg is broken in production") was not: search.go calls
// RipgrepPath() on every Grep, so ripgrep was already wired — lazily. The real
// defect this file pins is the one that made the question unanswerable, because
// resolution failed silently:
//
//   - exec.LookPath hands Windows' PATH to filepath.SplitList, which swallows
//     everything between a stray '"' and the next quote. One bad segment splices
//     the rest of PATH into an unopenable directory, so rg/npm/node all disappear
//     while their files are still on disk. Measured on the production PATH: 120
//     ';'-segments collapse to 50, and `...\WinGet\Links\rg.exe` becomes
//     unreachable.
//
// These tests are hermetic: they build a synthetic PATH with a real, existing rg
// directory but a deliberately corrupted segment, and assert the scanner still
// finds it. No test installs anything (TestMain pins NORMA_RIPGREP_NO_INSTALL).

import (
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// f272RequireWindows is skipped elsewhere because both the quote-splicing bug and
// the .exe extension handling are Windows-specific.
func f272RequireWindows(t *testing.T) {
	t.Helper()
	if runtime.GOOS != "windows" {
		t.Skip("PATH quote corruption and PATHEXT-style resolution are Windows-specific")
	}
}

// f272WriteRg plants an executable placeholder named like a real rg in dir and
// returns dir. The content is irrelevant — resolution only stats the path.
func f272WriteRg(t *testing.T, dir, name string) string {
	t.Helper()
	if err := os.MkdirAll(dir, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, name), []byte("placeholder"), 0o644); err != nil {
		t.Fatal(err)
	}
	return dir
}

// TestF272RobustLookPathSkipsMalformedSegment is the core red/green case: a
// malformed segment BEFORE the real directory must not hide rg.
func TestF272RobustLookPathSkipsMalformedSegment(t *testing.T) {
	f272RequireWindows(t)

	rgDir := f272WriteRg(t, t.TempDir(), "rg.exe")
	// A segment with a trailing quote is exactly the shape observed in the
	// production registry: `...\Windows Performance Toolkit"`.
	bad := `C:\Program Files (x86)\Windows Kits\10\Windows Performance Toolkit"`
	path := strings.Join([]string{bad, rgDir, `C:\Windows`}, ";")

	t.Setenv("PATH", path)

	// Document the defect being compensated for: plain LookPath must fail here,
	// otherwise this test proves nothing about the fallback.
	// (If a future Go release stops splicing, this assertion fails and the
	// fallback can be reconsidered — that is the intent, not a flake.)
	if p, err := exec.LookPath("rg"); err == nil {
		t.Fatalf("precondition: exec.LookPath unexpectedly resolved rg at %q — "+
			"the stdlib bug this fallback compensates for no longer exists", p)
	}

	got := robustLookPath("rg")
	if got == "" {
		t.Fatalf("robustLookPath did not find rg in %q with PATH=%q", rgDir, path)
	}
	if filepath.Dir(got) != rgDir {
		t.Fatalf("robustLookPath resolved %q, want a path inside %q", got, rgDir)
	}
}

// TestF272RobustLookPathFindsExtensionless covers defect 2: LookPath does not try
// PATHEXT, so a Windows rg.exe is missed by a bare "rg" lookup.
func TestF272RobustLookPathFindsExtensionless(t *testing.T) {
	f272RequireWindows(t)

	rgDir := f272WriteRg(t, t.TempDir(), "rg.exe")
	t.Setenv("PATH", rgDir)

	got := robustLookPath("rg")
	if !strings.EqualFold(filepath.Base(got), "rg.exe") {
		t.Fatalf("robustLookPath = %q, want rg.exe inside %q", got, rgDir)
	}
}

// TestF272RobustLookPathCleanPathUnchanged pins the no-regression contract: on a
// well-formed PATH the fallback must agree with exec.LookPath exactly, so the fix
// changes behaviour only where LookPath already failed.
func TestF272RobustLookPathCleanPathUnchanged(t *testing.T) {
	f272RequireWindows(t)

	rgDir := f272WriteRg(t, t.TempDir(), "rg.exe")
	clean := strings.Join([]string{rgDir, `C:\Windows`}, ";")
	t.Setenv("PATH", clean)

	want, err := exec.LookPath("rg")
	if err != nil {
		t.Fatalf("precondition: LookPath should succeed on a clean PATH: %v", err)
	}
	if got := robustLookPath("rg"); got != want {
		t.Fatalf("robustLookPath = %q, LookPath = %q; the fallback must not diverge "+
			"on a well-formed PATH", got, want)
	}
}

// TestF272RobustLookPathSkipsEmptyAndQuoteSegments checks that no candidate is
// fabricated out of a degenerate segment (an empty segment means CWD, which must
// never be searched implicitly).
func TestF272RobustLookPathSkipsEmptyAndQuoteSegments(t *testing.T) {
	f272RequireWindows(t)

	// An rg.exe in the CWD must NOT be picked up via an empty PATH segment.
	cwd := t.TempDir()
	f272WriteRg(t, cwd, "rg.exe")
	t.Chdir(cwd)

	t.Setenv("PATH", ";"+`"`+";;")
	if got := robustLookPath("rg"); got != "" {
		t.Fatalf("robustLookPath scanned an empty/quoted segment and returned %q", got)
	}
}

// TestF272EnsureRipgrepReportsDegradedState pins that the now-wired entry point
// resolves and, when rg is genuinely unavailable, returns "" rather than blocking
// or panicking — the Go walk is the documented fallback.
func TestF272EnsureRipgrepReportsDegradedState(t *testing.T) {
	t.Setenv("NORMA_RIPGREP_NO_INSTALL", "1")
	t.Setenv("PATH", t.TempDir()) // empty dir: provably no rg
	os.Unsetenv("NORMA_DISABLE_RIPGREP")
	resetRipgrepPathForTest()

	if got := EnsureRipgrep(); got != "" {
		t.Fatalf("EnsureRipgrep = %q, want \"\" (Go fallback) when rg is absent", got)
	}
}

// TestF272EnsureRipgrepHonoursDisable pins the existing escape hatch still wins.
func TestF272EnsureRipgrepHonoursDisable(t *testing.T) {
	t.Setenv("NORMA_DISABLE_RIPGREP", "1")
	resetRipgrepPathForTest()

	if got := EnsureRipgrep(); got != "" {
		t.Fatalf("EnsureRipgrep = %q, want \"\" under NORMA_DISABLE_RIPGREP", got)
	}
}
