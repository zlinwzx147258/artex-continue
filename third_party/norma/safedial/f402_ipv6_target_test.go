package safedial

import (
	"net/http"
	"strings"
	"testing"
	"time"
)

// TestF402CheckTargetBlocksPortlessAndZonedIPv6 verifies NC-04: port-less
// bracketed IPv6 literals and zoned IPv6 addresses must NOT fail open in
// CheckTarget.
func TestF402CheckTargetBlocksPortlessAndZonedIPv6(t *testing.T) {
	t.Setenv(AllowSensitiveEnv, "")

	alwaysBlocked := []string{
		"[::ffff:169.254.169.254]",
		"[::ffff:169.254.169.254]:80",
		"[fe80::1]",
		"[fe80::1%eth0]",
		"[fe80::1%eth0]:80",
		"[::]",
		"[::]:8080",
		"[64:ff9b::169.254.169.254]",
		"[ff02::1]",
	}
	for _, hostport := range alwaysBlocked {
		for _, mode := range []Mode{ModeSensitive, ModeStrict} {
			err := CheckTarget(hostport, mode)
			if err == nil {
				t.Errorf("CheckTarget(%q, %v) returned nil — IPv6 SSRF bypass!", hostport, mode)
			} else if !strings.Contains(err.Error(), "safedial:") {
				t.Errorf("CheckTarget(%q, %v) error=%v, want safedial refusal", hostport, mode, err)
			}
		}
	}

	// [::1] (loopback) is allowed in ModeSensitive and refused in ModeStrict.
	if err := CheckTarget("[::1]", ModeSensitive); err != nil {
		t.Errorf("CheckTarget([::1], ModeSensitive) unexpectedly refused: %v", err)
	}
	if err := CheckTarget("[::1]", ModeStrict); err == nil || !strings.Contains(err.Error(), "safedial:") {
		t.Errorf("CheckTarget([::1], ModeStrict) = %v, want safedial refusal", err)
	}

	// Global IPv6 literal and DNS hostnames remain allowed at the request layer.
	for _, allowed := range []string{"[2001:db8:1:2::]", "[2001:db8:1:2::]:443", "example.com", "example.com:443"} {
		for _, mode := range []Mode{ModeSensitive, ModeStrict} {
			if err := CheckTarget(allowed, mode); err != nil {
				t.Errorf("CheckTarget(%q, %v) unexpectedly refused: %v", allowed, mode, err)
			}
		}
	}
}

// TestF402GuardRequestsBlocksPortlessIPv6BehindProxy verifies NC-04 end-to-end
// through http.Client + GuardRequests when HTTP_PROXY is set in the environment.
func TestF402GuardRequestsBlocksPortlessIPv6BehindProxy(t *testing.T) {
	t.Setenv(AllowSensitiveEnv, "")
	t.Setenv("HTTP_PROXY", "http://127.0.0.1:31077")
	t.Setenv("http_proxy", "http://127.0.0.1:31077")
	t.Setenv("NO_PROXY", "")
	t.Setenv("no_proxy", "")

	sensitive := &http.Client{Transport: GuardRequests(nil, ModeSensitive), Timeout: 2 * time.Second}
	for _, rawURL := range []string{
		"http://[::ffff:169.254.169.254]/latest/meta-data/",
		"http://[fe80::1%25eth0]/",
		"http://[::]/",
	} {
		if resp, err := sensitive.Get(rawURL); err == nil {
			resp.Body.Close()
			t.Fatalf("ModeSensitive allowed %s behind proxy", rawURL)
		} else if !strings.Contains(err.Error(), "safedial:") {
			t.Fatalf("ModeSensitive did not refuse %s via safedial: %v", rawURL, err)
		}
	}

	strict := &http.Client{Transport: GuardRequests(nil, ModeStrict), Timeout: 2 * time.Second}
	if resp, err := strict.Get("http://[::1]/"); err == nil {
		resp.Body.Close()
		t.Fatal("ModeStrict allowed http://[::1]/ behind proxy")
	} else if !strings.Contains(err.Error(), "safedial:") {
		t.Fatalf("ModeStrict did not refuse http://[::1]/ via safedial: %v", err)
	}
}
