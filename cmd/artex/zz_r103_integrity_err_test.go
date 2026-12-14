//go:build windows

package main

import (
	"fmt"
	"strings"
	"syscall"
	"testing"
)

// R103 · cross-review of F153's new cmd/artex/integrity_windows.go.
//
// syscall.(*Proc).Call returns its last value as a syscall.Errno, which is
// converted to a non-nil `error` interface even when the failing call set no
// last-error (Errno(0) stringifies as "The operation completed successfully.").
// Wrapping that with %w produced a self-contradicting message —
// "GetTokenInformation(TokenIntegrityLevel): The operation completed
// successfully." — and a nil error would render as the literal "%!w(<nil>)".
// Both hide the real cause on exactly the path an operator is reading to find
// out why the integrity self-check failed.
//
// The same guard already exists in this repo for the identical Win32 pattern
// (server/diskguard_windows.go, diskProbeVolume), and this new file did not
// carry it over.

// TestR103Win32CallErrorNeverSaysSuccess is the red/green judgement: for the
// no-last-error cases the produced error must be a real statement of failure,
// never the OS's success text and never a formatting artifact.
func TestR103Win32CallErrorNeverSaysSuccess(t *testing.T) {
	for _, callErr := range []error{nil, syscall.Errno(0)} {
		err := win32CallError("GetTokenInformation(TokenIntegrityLevel)", callErr)
		if err == nil {
			t.Fatalf("callErr=%v produced a nil error", callErr)
		}
		msg := err.Error()
		if strings.Contains(msg, "completed successfully") {
			t.Errorf("callErr=%v: message claims success on a failure path: %q", callErr, msg)
		}
		if strings.Contains(msg, "%!w") {
			t.Errorf("callErr=%v: unformatted verb leaked into the message: %q", callErr, msg)
		}
		if !strings.Contains(msg, "GetTokenInformation(TokenIntegrityLevel)") {
			t.Errorf("callErr=%v: message lost the operation name: %q", callErr, msg)
		}
	}
	// The pre-fix form is what the defect was: demonstrate it, so this test fails
	// if anyone reintroduces the bare %w.
	preFix := fmt.Errorf("GetTokenInformation(TokenIntegrityLevel): %w", syscall.Errno(0))
	if !strings.Contains(preFix.Error(), "completed successfully") {
		t.Errorf("premise changed: bare %%w of Errno(0) no longer says success: %q", preFix.Error())
	}
}

// A real errno must survive unchanged and stay errors.Is-matchable, so the fix
// cannot trade one misleading message for another.
func TestR103Win32CallErrorPreservesRealErrno(t *testing.T) {
	real := syscall.ERROR_PRIVILEGE_NOT_HELD
	err := win32CallError("SetTokenInformation(TokenIntegrityLevel)", real)
	if !strings.Contains(err.Error(), real.Error()) {
		t.Errorf("real errno text was dropped: %q", err.Error())
	}
	if got := err.Error(); !strings.Contains(got, "SetTokenInformation") {
		t.Errorf("message lost the operation name: %q", got)
	}
}

// =====================================================================
// R103 · D/E batch: `checkIntegrity` was fail-OPEN on the read error path.
//
// It returned as soon as currentIntegrityLevel() failed, so
// applyIntegrityPolicy was never reached. With `integrity: low` configured the
// worker-shell sandbox therefore never applied, and the only trace was a WARN
// that said "本次未做完整性自检" — nothing told the operator that an explicitly
// requested security policy had been skipped. The downgrade does not need to
// know the current level (F153 measured Medium->Low succeeding with no
// privilege), so refusing to apply it on a read failure is a silent fail-open
// introduced by the same batch that added the policy.
// =====================================================================

// TestR103ConfiguredLowPolicyAppliesEvenIfLevelReadFails is the red/green: the
// downgrade must still be attempted when the level cannot be read.
func TestR103ConfiguredLowPolicyAppliesEvenIfLevelReadFails(t *testing.T) {
	origRead, origSet := integrityLevelReader, integrityLevelSetter
	t.Cleanup(func() { integrityLevelReader, integrityLevelSetter = origRead, origSet })

	integrityLevelReader = func() (integrityLevel, error) {
		return integrityLevel{}, syscall.ERROR_ACCESS_DENIED
	}
	var setCalls []uint32
	integrityLevelSetter = func(rid uint32) error {
		setCalls = append(setCalls, rid)
		return nil
	}

	checkIntegrity(integrityPolicyLow)

	if len(setCalls) != 1 || setCalls[0] != integrityLowRID {
		t.Fatalf("integrity=low was NOT applied after a level-read failure (calls=%v): the configured sandbox silently does not exist", setCalls)
	}
}

// `medium` must NOT be blindly applied when the level is unknown: the call would
// lower an already-High process to Medium. It must be skipped — but the skip has
// to be reported, so it is not the silent version of the same bug.
func TestR103MediumPolicyIsNotBlindlyAppliedWhenLevelUnknown(t *testing.T) {
	origRead, origSet := integrityLevelReader, integrityLevelSetter
	t.Cleanup(func() { integrityLevelReader, integrityLevelSetter = origRead, origSet })

	integrityLevelReader = func() (integrityLevel, error) {
		return integrityLevel{}, syscall.ERROR_ACCESS_DENIED
	}
	called := false
	integrityLevelSetter = func(uint32) error { called = true; return nil }

	checkIntegrity(integrityPolicyMedium)

	if called {
		t.Error("integrity=medium must not rewrite the token when the current level is unknown (it could downgrade a High process)")
	}
}

// The healthy path is untouched: a readable level still flows through the normal
// advisory + policy path.
func TestR103ReadableLevelStillUsesNormalPath(t *testing.T) {
	origRead, origSet := integrityLevelReader, integrityLevelSetter
	t.Cleanup(func() { integrityLevelReader, integrityLevelSetter = origRead, origSet })

	integrityLevelReader = func() (integrityLevel, error) {
		return classifyIntegrity(integrityMediumRID, "S-1-16-8192"), nil
	}
	called := false
	integrityLevelSetter = func(uint32) error { called = true; return nil }

	checkIntegrity(integrityPolicyLow) // Medium -> Low is a legitimate downgrade
	if !called {
		t.Error("readable Medium level + integrity=low should still downgrade")
	}

	called = false
	checkIntegrity(integrityPolicyMedium) // already Medium: nothing to do
	if called {
		t.Error("already-Medium must be a no-op")
	}
}
