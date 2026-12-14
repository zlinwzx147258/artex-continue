//go:build !windows

package main

// F153 unit tests for the non-Windows integrity twin.
//
// Unix has no integrity level, so there is nothing to read; what must be tested is that
// the config vocabulary behaves identically to Windows, and that asking for a level
// change is *reported as unsupported* rather than silently ignored.

import (
	"bytes"
	"log"
	"strings"
	"testing"
)

func TestResolveIntegrityPolicyNonWindows(t *testing.T) {
	for _, tc := range []struct {
		in   string
		want IntegrityPolicy
	}{
		{"", integrityPolicyCurrent},
		{"current", integrityPolicyCurrent},
		{"CURRENT", integrityPolicyCurrent},
		{" medium ", integrityPolicyMedium},
		{"Low", integrityPolicyLow},
	} {
		got, err := resolveIntegrityPolicy(tc.in)
		if err != nil {
			t.Errorf("resolveIntegrityPolicy(%q): unexpected error %v", tc.in, err)
			continue
		}
		if got != tc.want {
			t.Errorf("resolveIntegrityPolicy(%q) = %v, want %v", tc.in, got, tc.want)
		}
	}
	if _, err := resolveIntegrityPolicy("mediun"); err == nil {
		t.Error("a typo must be rejected, not silently treated as the default")
	}
	if integrityPlatformSupported {
		t.Error("integrityPlatformSupported must be false off Windows")
	}
}

// The default policy must be a true no-op: no log output at all.
func TestCheckIntegritySilentForCurrentPolicy(t *testing.T) {
	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)

	checkIntegrity(integrityPolicyCurrent)
	if buf.Len() != 0 {
		t.Errorf("current policy should log nothing, got: %s", buf.String())
	}
}

// An explicit "low"/"medium" off Windows must say it does not apply — staying silent
// is how a configured-but-ignored setting goes unnoticed.
func TestCheckIntegrityReportsUnsupportedPolicies(t *testing.T) {
	for _, p := range []IntegrityPolicy{integrityPolicyMedium, integrityPolicyLow} {
		var buf bytes.Buffer
		old := log.Writer()
		log.SetOutput(&buf)
		checkIntegrity(p)
		log.SetOutput(old)

		out := buf.String()
		if !strings.Contains(out, "不生效") {
			t.Errorf("policy %s: expected an 'unsupported on this platform' message, got: %q", integrityPolicyName(p), out)
		}
		if !strings.Contains(out, integrityPolicyName(p)) {
			t.Errorf("policy %s: message should name the configured policy, got: %q", integrityPolicyName(p), out)
		}
	}
}

// reportIntegrityPolicy must surface an invalid config value instead of ignoring it.
func TestReportIntegrityPolicyRejectsInvalidValue(t *testing.T) {
	t.Setenv("ARTEX_INTEGRITY", "bogus")

	var buf bytes.Buffer
	old := log.Writer()
	log.SetOutput(&buf)
	defer log.SetOutput(old)
	reportIntegrityPolicy()

	if !strings.Contains(buf.String(), "无效") {
		t.Errorf("invalid integrity value should be reported, got: %q", buf.String())
	}
}
