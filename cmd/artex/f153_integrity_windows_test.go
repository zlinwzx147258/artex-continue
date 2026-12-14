//go:build windows

package main

// F153 unit tests for the process-integrity self-check.
//
// The problem this file has to work around: the test binary's own token is Medium
// (S-1-16-8192) on a normal host, and a test cannot give *itself* Low without
// ERROR_PRIVILEGE_NOT_HELD (measured: SetTokenInformation Low→Medium fails with "A
// required privilege is not held by the client"). So the Low-token branch can never be
// exercised by running a real Low process here.
//
// The branch is therefore tested by parameterising the level into integrityAdvisory —
// the pure decision/wording core — while currentIntegrityLevel (the real Win32 read)
// is tested separately against whatever level this process really has.

import (
	"fmt"
	"os"
	"os/exec"
	"strings"
	"testing"
)

func TestClassifyIntegrityNamesAndMediumGate(t *testing.T) {
	cases := []struct {
		name        string
		rid         uint32
		wantName    string
		atLeastMed  bool
		description string
	}{
		{"untrusted", integrityUntrustedRID, "Untrusted", false, "S-1-16-0"},
		{"low", integrityLowRID, "Low", false, "S-1-16-4096 — the incident's level"},
		{"medium", integrityMediumRID, "Medium", true, "the healthy level"},
		{"high", integrityHighRID, "High", true, "over-privileged for this service"},
		{"system", integritySystemRID, "System", true, ""},
		{"protected", integrityProtectedRID, "Protected", true, ""},
		{"unnamed-but-low", 0x1800, "below-Medium (S-1-16-6144)", false, "Windows allows intermediate RIDs"},
		{"unnamed-but-high", 0x2800, "above-Medium (S-1-16-10240)", true, ""},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			lvl := classifyIntegrity(tc.rid, fmt.Sprintf("S-1-16-%d", tc.rid))
			if lvl.Name != tc.wantName {
				t.Errorf("Name = %q, want %q", lvl.Name, tc.wantName)
			}
			if lvl.AtLeastMedium() != tc.atLeastMed {
				t.Errorf("AtLeastMedium() = %v, want %v", lvl.AtLeastMedium(), tc.atLeastMed)
			}
			if lvl.SID != fmt.Sprintf("S-1-16-%d", tc.rid) {
				t.Errorf("SID = %q", lvl.SID)
			}
			if lvl.RID != tc.rid {
				t.Errorf("RID = %#x, want %#x", lvl.RID, tc.rid)
			}
		})
	}
}

// The heart of the report: a below-Medium level MUST produce a warning that names the
// level, explains the consequence, and gives an executable fix command with the real
// (dynamic, quoted) executable path — never a hardcoded one.
func TestIntegrityAdvisoryWarnsBelowMediumWithFixCommand(t *testing.T) {
	const exe = `C:\Program Files\ARTEX\artex.exe` // deliberately has a space
	low := classifyIntegrity(integrityLowRID, "S-1-16-4096")

	lines := integrityAdvisory(low, exe)
	joined := strings.Join(lines, "\n")
	if joined == "" {
		t.Fatal("no advisory produced for a Low-integrity process (a silent downgrade is the bug being fixed)")
	}

	mustContain := []string{
		"[WARN]",
		"S-1-16-4096",                 // states the actual level, not a generic message
		"低于 Medium",                  // states the threshold
		"无法写入 Medium 位置",           // names the consequence for worker shells
		"内存读取/注入",                  // names the cross-process consequence
		"低完整性",                      // names the usual cause
	}
	for _, want := range mustContain {
		if !strings.Contains(joined, want) {
			t.Errorf("advisory missing %q\n--- got ---\n%s", want, joined)
		}
	}

	// The fix command must be the exact, runnable one and must carry the dynamic path
	// (quoted, because install paths contain spaces).
	wantFix := `icacls "C:\Program Files\ARTEX\artex.exe" /setintegritylevel Medium`
	if !strings.Contains(joined, wantFix) {
		t.Errorf("advisory missing runnable fix command\ngot:  %s\nwant: %s", joined, wantFix)
	}
	if !strings.Contains(joined, `icacls "C:\Program Files\ARTEX\artex.exe"`) {
		t.Errorf("self-check icacls command missing the dynamic executable path:\n%s", joined)
	}
	// A hardcoded path would make the instruction wrong on every other install.
	if strings.Contains(joined, `"artex.exe"`) {
		t.Error("fix command appears to be hardcoded to a bare artex.exe instead of os.Executable()")
	}
	for _, line := range lines {
		if !strings.HasPrefix(line, "[WARN]") {
			t.Errorf("below-Medium advisory line is not marked as a warning: %q", line)
		}
	}
}

// Untrusted (S-1-16-0) is also below Medium, so it must warn too.
func TestIntegrityAdvisoryWarnsForUntrusted(t *testing.T) {
	lines := integrityAdvisory(classifyIntegrity(integrityUntrustedRID, "S-1-16-0"), "artex.exe")
	if len(lines) == 0 {
		t.Fatal("Untrusted must warn as well (it is below Medium)")
	}
	if !strings.Contains(strings.Join(lines, "\n"), "S-1-16-0") {
		t.Error("Untrusted advisory does not name the level")
	}
}

// Medium is the healthy case and must stay quiet: warning on the normal path would
// train the operator to ignore the warning that matters.
func TestIntegrityAdvisorySilentAtMedium(t *testing.T) {
	if lines := integrityAdvisory(classifyIntegrity(integrityMediumRID, "S-1-16-8192"), "artex.exe"); len(lines) != 0 {
		t.Errorf("Medium must produce no advisory, got %v", lines)
	}
}

// Above Medium is reported (over-privileged), but as a note, not a [WARN].
func TestIntegrityAdvisoryNotesAboveMedium(t *testing.T) {
	lines := integrityAdvisory(classifyIntegrity(integrityHighRID, "S-1-16-12288"), "artex.exe")
	if len(lines) == 0 {
		t.Fatal("High integrity should be recorded")
	}
	joined := strings.Join(lines, "\n")
	if strings.Contains(joined, "[WARN]") {
		t.Errorf("above-Medium is informational, not a warning: %s", joined)
	}
	if !strings.Contains(joined, "高于 Medium") {
		t.Errorf("unexpected wording: %s", joined)
	}
}

// currentIntegrityLevel exercises the real Win32 path (OpenProcessToken +
// GetTokenInformation(TokenIntegrityLevel) + SID parsing). It cannot assert a specific
// level — it asserts the plumbing works and returns a self-consistent result.
func TestCurrentIntegrityLevelReadsRealToken(t *testing.T) {
	lvl, err := currentIntegrityLevel()
	if err != nil {
		t.Fatalf("currentIntegrityLevel: %v", err)
	}
	if lvl.RID == 0 {
		t.Errorf("RID = 0 (Untrusted); a normal test process is Medium — parsing likely failed")
	}
	if got, want := lvl.SID, fmt.Sprintf("S-1-16-%d", lvl.RID); got != want {
		t.Errorf("SID %q is inconsistent with RID %#x (want %q)", got, lvl.RID, want)
	}
	if lvl.Name == "" {
		t.Error("empty level name")
	}
	// Sanity: the RID must round-trip through the same parser used on the SID.
	if !strings.HasPrefix(lvl.SID, "S-1-16-") {
		t.Errorf("SID %q is not an integrity SID (S-1-16-<rid>)", lvl.SID)
	}
	t.Logf("this test process really is: %s (RID %#x)", lvl, lvl.RID)
}

// setCurrentIntegrityLevel must lower the level without any privilege and must refuse
// to raise it (the privilege asymmetry the config design depends on). This asserts the
// *documented* failure mode rather than assuming it.
//
// Run in a child process on purpose: lowering integrity is irreversible for the process
// that does it, and a Low test binary can no longer create files in the Medium-labeled
// default temp directory — which would destabilise the rest of this package's tests. The
// child re-executes this same test binary, so the Win32 calls are still really exercised.
func TestSetCurrentIntegrityLevelDowngradeWorksElevationDoesNot(t *testing.T) {
	self, err := os.Executable()
	if err != nil {
		t.Skipf("cannot locate the test binary to re-exec: %v", err)
	}
	cmd := exec.Command(self, "-test.run=^TestIntegrityLoweringSubprocess$", "-test.v")
	cmd.Env = append(os.Environ(), integritySubprocessEnv+"=1")
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("subprocess failed (%v); this is a real failure of the downgrade path:\n%s", err, out)
	}
	got := string(out)
	t.Logf("subprocess output:\n%s", got)
	for _, want := range []string{
		"BEFORE=RID_AT_LEAST_MEDIUM",
		"DOWNGRADE_ERR=<nil>",
		"AFTER_LOW=true",
		"ELEVATE_REFUSED=true",
	} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in subprocess output:\n%s", want, got)
		}
	}
}

// integritySubprocessEnv marks the re-executed helper run.
const integritySubprocessEnv = "F153_INTEGRITY_SUBPROCESS"

// TestIntegrityLoweringSubprocess is the child half of the test above. It is skipped
// unless explicitly re-executed with integritySubprocessEnv set.
func TestIntegrityLoweringSubprocess(t *testing.T) {
	if os.Getenv(integritySubprocessEnv) != "1" {
		t.Skip("helper: only run via TestSetCurrentIntegrityLevelDowngradeWorksElevationDoesNot")
	}

	before, err := currentIntegrityLevel()
	if err != nil {
		t.Fatalf("currentIntegrityLevel: %v", err)
	}
	if before.AtLeastMedium() {
		fmt.Println("BEFORE=RID_AT_LEAST_MEDIUM")
	} else {
		fmt.Printf("BEFORE=BELOW_MEDIUM(%s)\n", before)
	}

	// Lowering needs no privilege.
	fmt.Printf("DOWNGRADE_ERR=%v\n", setCurrentIntegrityLevel(integrityLowRID))
	after, err := currentIntegrityLevel()
	if err != nil {
		t.Fatalf("currentIntegrityLevel after downgrade: %v", err)
	}
	fmt.Printf("AFTER_LOW=%v (level=%s)\n", after.RID == integrityLowRID, after)

	// Raising back is the documented failure for a non-elevated token. If this host
	// runs the test elevated (SeTcbPrivilege held), report that instead of failing.
	err = setCurrentIntegrityLevel(integrityMediumRID)
	if err == nil {
		fmt.Println("ELEVATE_REFUSED=false (host holds the privilege — see the advisory tests for the refusal wording)")
	} else {
		fmt.Printf("ELEVATE_REFUSED=true\nELEVATE_ERR=%v\n", err)
	}
	fmt.Println("SUBPROCESS_DONE")
}
