package tool

// F279: the one networked action in this package — a global
// `npm install -g @vscode/ripgrep` — must never run unless a human opted in.
//
// State before this file: resolution installed ripgrep BY DEFAULT whenever rg was
// not resolvable and NORMA_RIPGREP_NO_INSTALL happened to be unset. F272 then
// wired EnsureRipgrep into cmd/artex/main.go:141, moving that install from the
// first Grep call to BOOT. On the production host both variables are empty and a
// single stray '"' in PATH hides rg, npm AND node from exec.LookPath (measured:
// 117 ';'-segments collapse to 47), so the default branch was the LIVE branch:
// every artex start would reach the network.
//
// The defect is a DEFAULT, not a call site, so the tests below assert the default
// rather than the presence of a guard. A recorder stands in for npm: it is a real
// executable that leaves a marker file when invoked, so "no install attempted" is
// an observable absence rather than an argument about branches. That matters
// because a test asserting `RipgrepPath() == ""` passes both when installation is
// correctly forbidden AND when it was attempted and failed — the marker is what
// distinguishes the two.
//
// Every assertion goes through the PRODUCTION entry points (RipgrepPath /
// EnsureRipgrep / resolveRipgrep), never a hand-rolled copy of the decision.

import (
	"bytes"
	"log"
	"os"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
)

// f279NpmRecorder plants a fake `npm` on its own directory and returns (dir,
// marker). The fake writes marker when executed, so the marker's existence is
// proof that an install was ATTEMPTED. Content is platform-shape only: Windows
// needs a .cmd shim because npm really is npm.cmd there.
func f279NpmRecorder(t *testing.T) (dir, marker string) {
	t.Helper()
	dir = t.TempDir()
	marker = filepath.Join(dir, "install-was-attempted.txt")
	if runtime.GOOS == "windows" {
		body := "@echo off\r\necho ran > \"%~dp0install-was-attempted.txt\"\r\nexit /b 0\r\n"
		if err := os.WriteFile(filepath.Join(dir, "npm.cmd"), []byte(body), 0o755); err != nil {
			t.Fatal(err)
		}
		return dir, marker
	}
	body := "#!/bin/sh\n: > \"$(dirname \"$0\")/install-was-attempted.txt\"\nexit 0\n"
	if err := os.WriteFile(filepath.Join(dir, "npm"), []byte(body), 0o755); err != nil {
		t.Fatal(err)
	}
	return dir, marker
}

// f279Env restores a "nothing configured" environment: TestMain pins
// NORMA_RIPGREP_NO_INSTALL=1 for the whole binary, so the production default can
// only be observed after clearing it explicitly.
func f279Env(t *testing.T) {
	t.Helper()
	t.Setenv("NORMA_DISABLE_RIPGREP", "")
	t.Setenv("NORMA_RIPGREP_NO_INSTALL", "")
	t.Setenv("NORMA_RIPGREP_ALLOW_INSTALL", "")
	t.Cleanup(resetRipgrepPathForTest)
	resetRipgrepPathForTest()
}

// TestF279DefaultForbidsInstall is the core secure-default assertion: with rg
// absent, npm present and NOTHING configured, resolution must not execute npm.
//
// RED (pre-fix): resolveRipgrep falls through to installRipgrepViaNpm, the
// recorder runs, the marker exists — exactly the production boot behaviour.
// GREEN (post-fix): the marker is absent and resolution degrades to the Go walk.
func TestF279DefaultForbidsInstall(t *testing.T) {
	f279Env(t)
	npmDir, marker := f279NpmRecorder(t)
	t.Setenv("PATH", npmDir) // npm reachable, rg provably absent

	// Precondition: the recorder is genuinely reachable, otherwise "no marker"
	// would be vacuous and this test would pass for the wrong reason.
	if _, err := os.Stat(filepath.Join(npmDir, "npm.cmd")); err != nil && runtime.GOOS == "windows" {
		t.Fatalf("precondition: recorder missing: %v", err)
	}

	if got := RipgrepPath(); got != "" {
		t.Fatalf("RipgrepPath = %q, want \"\" (Go fallback, no install) by default", got)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("npm was executed with no opt-in: %s exists.\n"+
			"This is the F279 defect — the default must be \"never install\", not "+
			"\"install unless NORMA_RIPGREP_NO_INSTALL is set\".", marker)
	}
}

// TestF279EnsureRipgrepDoesNotInstallAtBoot pins the wiring F272 added: the boot
// entry point carries the same secure default. This is the exact call site
// (cmd/artex/main.go:141) that turned a latent default into a startup-time
// network call.
func TestF279EnsureRipgrepDoesNotInstallAtBoot(t *testing.T) {
	f279Env(t)
	npmDir, marker := f279NpmRecorder(t)
	t.Setenv("PATH", npmDir)

	if got := EnsureRipgrep(); got != "" {
		t.Fatalf("EnsureRipgrep = %q, want \"\" when only npm is available", got)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("BOOT PATH INSTALLED RIPGREP with no opt-in (%s exists)", marker)
	}
}

// TestF279ExplicitOptInStillInstalls is the control that keeps the fix honest:
// the opt-in must actually reach npm. Without this, a resolution that never
// installs at all would satisfy the tests above while silently deleting a
// documented development workflow.
func TestF279ExplicitOptInStillInstalls(t *testing.T) {
	f279Env(t)
	npmDir, marker := f279NpmRecorder(t)
	t.Setenv("PATH", npmDir)
	t.Setenv("NORMA_RIPGREP_ALLOW_INSTALL", "1")
	resetRipgrepPathForTest()

	_ = RipgrepPath()

	if _, err := os.Stat(marker); err != nil {
		t.Fatalf("NORMA_RIPGREP_ALLOW_INSTALL=1 did not reach npm (%s missing: %v): "+
			"the explicit opt-in is the only sanctioned path to installing", marker, err)
	}
}

// TestF279NoInstallBeatsAllowInstall pins precedence: the prohibition wins when
// both are set. main.go's belt-and-suspenders layer sets NO_INSTALL, so a stale
// ALLOW_INSTALL left in a shell profile must not resurrect the install.
func TestF279NoInstallBeatsAllowInstall(t *testing.T) {
	f279Env(t)
	npmDir, marker := f279NpmRecorder(t)
	t.Setenv("PATH", npmDir)
	t.Setenv("NORMA_RIPGREP_ALLOW_INSTALL", "1")
	t.Setenv("NORMA_RIPGREP_NO_INSTALL", "1")
	resetRipgrepPathForTest()

	_ = RipgrepPath()

	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("NORMA_RIPGREP_NO_INSTALL=1 did not beat ALLOW_INSTALL (%s exists)", marker)
	}
}

// TestF279InstallPolicyIgnoresNonTruthyValues pins the opt-in parser: only an
// explicit truthy value means yes. "" , "0" and "false" must all forbid, because
// the failure mode of a lenient parser is an unattended production install.
func TestF279InstallPolicyIgnoresNonTruthyValues(t *testing.T) {
	for _, v := range []string{"", "0", "false", "no", "off"} {
		t.Run("allow="+v, func(t *testing.T) {
			f279Env(t)
			npmDir, marker := f279NpmRecorder(t)
			t.Setenv("PATH", npmDir)
			t.Setenv("NORMA_RIPGREP_ALLOW_INSTALL", v)
			resetRipgrepPathForTest()

			_ = RipgrepPath()

			if _, err := os.Stat(marker); err == nil {
				t.Fatalf("NORMA_RIPGREP_ALLOW_INSTALL=%q was treated as consent (%s exists)", v, marker)
			}
		})
	}
	for _, v := range []string{"1", "true", "TRUE", "yes", " 1 "} {
		t.Run("truthy="+v, func(t *testing.T) {
			f279Env(t)
			npmDir, marker := f279NpmRecorder(t)
			t.Setenv("PATH", npmDir)
			t.Setenv("NORMA_RIPGREP_ALLOW_INSTALL", v)
			resetRipgrepPathForTest()

			_ = RipgrepPath()

			if _, err := os.Stat(marker); err != nil {
				t.Fatalf("NORMA_RIPGREP_ALLOW_INSTALL=%q is not accepted as consent", v)
			}
		})
	}
}

// TestF279ExistingRgIsUsedAndNeverInstalls guards requirement ③: forbidding
// INSTALL must not forbid USE. An rg that is genuinely resolvable wins, and the
// recorder must not run even with installation explicitly allowed.
func TestF279ExistingRgIsUsedAndNeverInstalls(t *testing.T) {
	f279Env(t)
	npmDir, marker := f279NpmRecorder(t)
	rgName := "rg"
	if runtime.GOOS == "windows" {
		rgName = "rg.exe"
	}
	rgDir := f279NpmRecorderDir(t)
	if err := os.WriteFile(filepath.Join(rgDir, rgName), []byte("placeholder"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", rgDir+string(os.PathListSeparator)+npmDir)
	t.Setenv("NORMA_RIPGREP_ALLOW_INSTALL", "1")
	resetRipgrepPathForTest()

	got := RipgrepPath()
	if got == "" {
		t.Fatalf("rg present in %q was not resolved", rgDir)
	}
	if !strings.EqualFold(filepath.Dir(got), rgDir) {
		t.Fatalf("resolved %q, want a path inside %q", got, rgDir)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("npm ran although rg was already resolvable (%s exists)", marker)
	}
}

// f279NpmRecorderDir is a plain scratch dir (no recorder) for tests that only
// need somewhere to plant an rg.
func f279NpmRecorderDir(t *testing.T) string {
	t.Helper()
	return t.TempDir()
}

// TestF279MalformedPathRecoversRgWithoutInstalling is the production shape: the
// stray '"' that hides rg from exec.LookPath sits BEFORE the real rg directory.
// Requirement ③: the fallback scanner must find rg, and no install may happen as
// a side effect of that recovery.
func TestF279MalformedPathRecoversRgWithoutInstalling(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("PATH quote corruption is Windows-specific")
	}
	f279Env(t)
	npmDir, marker := f279NpmRecorder(t)
	rgDir := t.TempDir()
	if err := os.WriteFile(filepath.Join(rgDir, "rg.exe"), []byte("placeholder"), 0o755); err != nil {
		t.Fatal(err)
	}
	bad := `C:\Program Files (x86)\Windows Kits\10\Windows Performance Toolkit"`
	// The malformed segment comes first, then the real rg — the production layout.
	t.Setenv("PATH", strings.Join([]string{bad, rgDir, npmDir}, ";"))
	t.Setenv("NORMA_RIPGREP_ALLOW_INSTALL", "1") // even with consent, rg wins
	resetRipgrepPathForTest()

	got := RipgrepPath()
	if got == "" {
		t.Fatalf("rg in %q was not recovered past the malformed segment", rgDir)
	}
	if !strings.EqualFold(filepath.Dir(got), rgDir) {
		t.Fatalf("resolved %q, want a path inside %q", got, rgDir)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("npm ran although the scanner had already found rg (%s exists)", marker)
	}
}

// TestF279BootLogStatesInstallPolicy pins requirement 5: the startup log must say
// what the install policy IS, not leave the operator to infer it. The pre-fix log
// distinguished only "disabled by NORMA_RIPGREP_NO_INSTALL" from "npm install
// failed", and on a secure-default host the first was never the true reason.
func TestF279BootLogStatesInstallPolicy(t *testing.T) {
	f279Env(t)
	t.Setenv("PATH", t.TempDir()) // no rg, no npm: pure degraded path
	resetRipgrepPathForTest()

	var buf bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(prev)

	_ = EnsureRipgrep()
	out := strings.ToLower(buf.String())
	if out == "" {
		t.Fatal("boot resolution logged nothing — the silent-failure defect again")
	}
	if !strings.Contains(out, "install") {
		t.Fatalf("boot log does not state the install policy: %q", buf.String())
	}
	if strings.Contains(out, "install failed") || strings.Contains(out, "npm install failed") {
		t.Fatalf("boot log claims an install FAILED when none was attempted: %q", buf.String())
	}
}

// TestF279RipgrepPathUnchangedWhenDisabled keeps the pre-existing kill switch
// intact: NORMA_DISABLE_RIPGREP must still force the Go walk regardless of the
// new install policy.
func TestF279RipgrepPathUnchangedWhenDisabled(t *testing.T) {
	f279Env(t)
	npmDir, marker := f279NpmRecorder(t)
	t.Setenv("PATH", npmDir)
	t.Setenv("NORMA_DISABLE_RIPGREP", "1")
	t.Setenv("NORMA_RIPGREP_ALLOW_INSTALL", "1")
	resetRipgrepPathForTest()

	if got := RipgrepPath(); got != "" {
		t.Fatalf("RipgrepPath = %q under NORMA_DISABLE_RIPGREP, want \"\"", got)
	}
	if _, err := os.Stat(marker); err == nil {
		t.Fatalf("npm ran under NORMA_DISABLE_RIPGREP (%s exists)", marker)
	}
}
