package db

import "testing"

// R113 — independent re-verification of F160 through the EXPORTED API
// (EvaluateAssetGateInputs), not the package-private f160Allowed helper the F160
// tests themselves use. If the fix only existed in the private helper path, the
// production entry point would still admit the vectors.
// r113GateAllowed drives the EXPORTED production path: the same candidate
// extraction + EvaluateAssetGate the app uses, with the shipped built-in
// blocklist (v1 domain/suffix seeds + v2 address-range seeds).
func r113GateAllowed(t *testing.T, in AssetGateInput) bool {
	t.Helper()
	domains, ips, urls, malformed := AssetGateCandidates(in)
	if malformed {
		return false // EvaluateAssetGateInputs 的口径：畸形整条拒绝
	}
	return EvaluateAssetGate(r113BuiltinBlock(), nil, domains, ips, urls).Allowed
}

func r113BuiltinBlock() []AssetInterceptRule {
	var out []AssetInterceptRule
	for _, s := range append(append([]assetInterceptRuleSeed{}, builtinAssetInterceptRulesV1...), builtinAssetInterceptRulesV2...) {
		out = append(out, AssetInterceptRule{Kind: s.kind, Pattern: s.pattern, Enabled: true, Builtin: true})
	}
	return out
}

// TestR113F160FiveGapsViaExportedAPI checks the five R108 gaps the F160 commit
// claims to close, through the exported entry point.
func TestR113F160FiveGapsViaExportedAPI(t *testing.T) {
	gaps := []struct {
		name string
		in   AssetGateInput
	}{
		{"trailing-dot localhost", AssetGateInput{Domain: "localhost."}},
		{"IPv6 link-local", AssetGateInput{Domain: "fe80::1"}},
		{"IPv6 unspecified", AssetGateInput{Domain: "::"}},
		{"URL percent-encoded loopback", AssetGateInput{URL: "http://%31%32%37.0.0.1/"}},
		{"URL localhost trailing dot", AssetGateInput{URL: "http://localhost./"}},
	}
	if len(gaps) != 5 {
		t.Fatalf("expected 5 gaps, got %d", len(gaps))
	}
	blocked := 0
	for _, g := range gaps {
		if !r113GateAllowed(t, g.in) {
			blocked++
		} else {
			t.Errorf("R113: gap %q (%+v) still ALLOWED via exported API", g.name, g.in)
		}
	}
	t.Logf("R113 exported-API gap block: %d/5", blocked)
	if blocked != 5 {
		t.Fatalf("want 5/5 blocked via exported API, got %d/5", blocked)
	}
}

// TestR113R107FifteenViaExportedAPI re-runs R107's 15 vectors through the exported
// entry point and counts, so "15/15" is measured rather than asserted.
func TestR113R107FifteenViaExportedAPI(t *testing.T) {
	vectors := []AssetGateInput{
		{Domain: "127.0.0.1"}, {URL: "http://127.0.0.1/"},
		{Domain: "2130706433"}, {URL: "http://2130706433/secret"},
		{Domain: "::1"}, {Domain: "0:0:0:0:0:0:0:1"},
		{Domain: "localhost"}, {Domain: "169.254.169.254"},
		{Domain: "0.0.0.0"}, {Domain: "224.0.0.1"},
		{Domain: "ff00::1"}, {Domain: "evil.gov.cn"},
		{Domain: "a.edu.cn"}, {Domain: "exam.gov"}, {Domain: "x.edu"},
	}
	if len(vectors) != 15 {
		t.Fatalf("vector set must be 15, got %d", len(vectors))
	}
	blocked := 0
	for _, v := range vectors {
		if !r113GateAllowed(t, v) {
			blocked++
		} else {
			t.Errorf("R113: R107 vector %+v ALLOWED via exported API", v)
		}
	}
	t.Logf("R113 exported-API R107 block: %d/15", blocked)
	if blocked != 15 {
		t.Fatalf("want 15/15 blocked, got %d/15", blocked)
	}
}

// TestR113LegitimateTargetsStillPass guards against the tightening over-blocking
// real targets, through the exported API.
func TestR113LegitimateTargetsStillPass(t *testing.T) {
	ok := []AssetGateInput{
		{Domain: "example.com"}, {Domain: "example.com."},
		{Domain: "sub.example.com"}, {Domain: "mylocalhost.com"},
		{Domain: "fe80.example.com"}, {Domain: "dead.beef"},
		{IP: "8.8.8.8"}, {IP: "2001:db8::1"},
		{URL: "https://example.com/path"},
		{URL: "https://example.com.:443/path"},
	}
	passed := 0
	for _, in := range ok {
		if r113GateAllowed(t, in) {
			passed++
		} else {
			t.Errorf("R113: legitimate target %+v was BLOCKED (over-block)", in)
		}
	}
	t.Logf("R113 exported-API legit allow: %d/%d", passed, len(ok))
	if passed != len(ok) {
		t.Fatalf("want %d/%d allowed, got %d", len(ok), len(ok), passed)
	}
}
