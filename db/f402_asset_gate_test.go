package db

import (
	"errors"
	"strings"
	"testing"
)

func f402BuiltinBlock() []AssetInterceptRule {
	var out []AssetInterceptRule
	for _, s := range append(append([]assetInterceptRuleSeed{}, builtinAssetInterceptRulesV1...), builtinAssetInterceptRulesV2...) {
		out = append(out, AssetInterceptRule{Kind: s.kind, Pattern: s.pattern, Enabled: true, Builtin: true})
	}
	return out
}

// TestF402B03MalformedAndBackslashURLBypassBlocked covers B-03:
// malformed URL path/query escapes, bad port, unbracketed IPv6, control bytes,
// and backslash authority delimiters must not fail open on either the write gate
// (AssetGateCandidates/EvaluateAssetGateInputs) or post-insert review (Asset.interceptCandidates).
func TestF402B03MalformedAndBackslashURLBypassBlocked(t *testing.T) {
	block := f402BuiltinBlock()
	mustReject := []string{
		"http://127.0.0.1/100%",
		"http://169.254.169.254/latest/?%",
		"http://target.gov.cn/50%",
		"http://127.0.0.1/path\x7f",
		"http://127.0.0.1:abc/",
		"http://::1/",
		"http://fe80::1/",
		`http://127.0.0.1\admin`,
		`http://%31%32%37.0.0.1\foo`,
		`http://evil.com\@127.0.0.1/`,
		`http://127.0.0.1\@evil.com/`,
	}
	for _, raw := range mustReject {
		d, idx := EvaluateAssetGateInputs(block, nil, []AssetGateInput{{Type: "service", URL: raw}})
		if d.Allowed || idx != 0 {
			t.Errorf("B-03 write gate allowed bypassed URL %q (allowed=%v idx=%d)", raw, d.Allowed, idx)
		}
		a := &Asset{Type: "service", ServiceType: "http", URL: raw}
		if d2 := EvaluateAssetGateForAsset(block, nil, a); d2.Allowed {
			t.Errorf("B-03 post-insert review allowed bypassed URL %q", raw)
		}
	}

	// Unparseable host forms (unclosed bracket / invalid host escape / empty host on parse error)
	// must set malformed=true and be rejected even with an empty blocklist.
	for _, raw := range []string{"http://[::1/", "http://%zz/", "http://256.0.0.1/100%", "://bad%"} {
		d, idx := EvaluateAssetGateInputs(nil, nil, []AssetGateInput{{Type: "service", URL: raw}})
		if d.Allowed || idx != 0 {
			t.Errorf("B-03 malformed URL %q was allowed under empty rules", raw)
		}
	}

	// Anti-regression invariant (db/asset_gate.go:265): clean URLs must keep len==1
	// and valid public URLs with unescaped '%' in path must not be false-positived.
	_, ips, _, m := AssetGateCandidates(AssetGateInput{URL: "http://127.0.0.1/"})
	if m || len(ips) != 1 || ips[0] != "127.0.0.1" {
		t.Fatalf("clean URL candidate invariant broken: ips=%v malformed=%v", ips, m)
	}
	doms, _, _, m := AssetGateCandidates(AssetGateInput{URL: "https://example.com/path"})
	if m || len(doms) != 1 || doms[0] != "example.com" {
		t.Fatalf("clean domain URL candidate invariant broken: doms=%v malformed=%v", doms, m)
	}
	if d, _ := EvaluateAssetGateInputs(block, nil, []AssetGateInput{{URL: "https://example.com/100%"}}); !d.Allowed {
		t.Errorf("legitimate public URL with raw %% in path over-blocked: %s", d.Reason)
	}
}

// TestF402B04SubdomainRecordValueGate covers B-04 in AssetGateCandidates and UpsertSubdomain.
func TestF402B04SubdomainRecordValueGate(t *testing.T) {
	block := f402BuiltinBlock()
	for _, rv := range [][]string{
		{"127.0.0.1"},
		{"169.254.169.254"},
		{"93.184.216.34, 127.0.0.1"},
		{"::1"},
		{"fe80::1"},
		{"256.0.0.1"},
	} {
		in := AssetGateInput{
			Type:        "subdomain",
			Domain:      "safe.example.com",
			RecordType:  "A",
			RecordValue: rv,
		}
		if d, idx := EvaluateAssetGateInputs(block, nil, []AssetGateInput{in}); d.Allowed || idx != 0 {
			t.Errorf("B-04 RecordValue %v was allowed on safe.example.com", rv)
		}
	}
	// Public A record stays allowed.
	if d, _ := EvaluateAssetGateInputs(block, nil, []AssetGateInput{{
		Type: "subdomain", Domain: "safe.example.com", RecordType: "A", RecordValue: []string{"93.184.216.34"},
	}}); !d.Allowed {
		t.Errorf("valid public A record rejected: %s", d.Reason)
	}
}

// TestF402B16CrossFieldAllowlistSmugglingBlocked covers B-16 on both AssetGateInput and *Asset.
func TestF402B16CrossFieldAllowlistSmugglingBlocked(t *testing.T) {
	allowDomain := []AssetInterceptRule{{Kind: "exact_domain", Pattern: "allowed.example.com", Enabled: true}}
	allowCIDR := []AssetInterceptRule{{Kind: "cidr", Pattern: "10.0.0.0/24", Enabled: true}}

	smuggled := []struct {
		name  string
		allow []AssetInterceptRule
		in    AssetGateInput
	}{
		{
			name:  "service with decorative allowed Domain and out-of-scope URL (typed)",
			allow: allowDomain,
			in:    AssetGateInput{Type: "service", Domain: "allowed.example.com", URL: "https://outofscope.org/"},
		},
		{
			name:  "service with decorative allowed Domain and out-of-scope URL (untyped legacy caller)",
			allow: allowDomain,
			in:    AssetGateInput{Domain: "allowed.example.com", URL: "https://outofscope.org/"},
		},
		{
			name:  "endpoint with decorative allowed Domain and out-of-scope URL",
			allow: allowDomain,
			in:    AssetGateInput{Type: "endpoint", Domain: "allowed.example.com", URL: "https://outofscope.org/api"},
		},
		{
			name:  "endpoint with allowed ServiceIP and out-of-scope URL",
			allow: allowCIDR,
			in:    AssetGateInput{Type: "endpoint", ServiceIP: "10.0.0.5", URL: "https://outofscope.org/api"},
		},
		{
			name:  "ip with allowed BoundDomains and out-of-scope IP (typed)",
			allow: allowDomain,
			in:    AssetGateInput{Type: "ip", IP: "203.0.113.50", BoundDomains: []string{"allowed.example.com"}},
		},
		{
			name:  "ip with allowed BoundDomains and out-of-scope IP (untyped legacy caller)",
			allow: allowDomain,
			in:    AssetGateInput{IP: "203.0.113.50", BoundDomains: []string{"allowed.example.com"}},
		},
		{
			name:  "ip with decorative allowed Domain and out-of-scope IP",
			allow: allowDomain,
			in:    AssetGateInput{Type: "ip", Domain: "allowed.example.com", IP: "203.0.113.50"},
		},
	}
	for _, tc := range smuggled {
		if d, idx := EvaluateAssetGateInputs(nil, tc.allow, []AssetGateInput{tc.in}); d.Allowed || idx != 0 {
			t.Errorf("B-16 %s: smuggled input passed allowlist", tc.name)
		}
	}

	// Stored Asset post-insert review must also reject smuggling.
	storedIP := &Asset{Type: "ip", IP: "203.0.113.50", BoundDomains: []string{"allowed.example.com"}}
	if d := EvaluateAssetGateForAsset(nil, allowDomain, storedIP); d.Allowed {
		t.Error("B-16 stored ip asset passed allowlist via BoundDomains")
	}
	storedSvc := &Asset{Type: "service", ServiceType: "http", Domain: "allowed.example.com", URL: "https://outofscope.org/"}
	if d := EvaluateAssetGateForAsset(nil, allowDomain, storedSvc); d.Allowed {
		t.Error("B-16 stored http service passed allowlist via decorative Domain")
	}

	// Legitimate primary targets still pass.
	if d, _ := EvaluateAssetGateInputs(nil, allowDomain, []AssetGateInput{{Type: "service", URL: "https://allowed.example.com/api"}}); !d.Allowed {
		t.Errorf("valid allowed service rejected: %s", d.Reason)
	}
	if d, _ := EvaluateAssetGateInputs(nil, allowCIDR, []AssetGateInput{{Type: "ip", IP: "10.0.0.5"}}); !d.Allowed {
		t.Errorf("valid allowed ip rejected: %s", d.Reason)
	}
}

// TestF402B15AddAgentScopeCIDRBoundsUnit verifies AddAgentScope rejects unbounded
// CIDRs (0.0.0.0/0, 10.0.0.0/8, ::/0, etc.) before touching the database.
func TestF402B15AddAgentScopeCIDRBoundsUnit(t *testing.T) {
	store := &AssetStore{}
	for _, bad := range []string{"0.0.0.0/0", "10.0.0.0/8", "10.0.0.0/15", "::/0", "2001:db8::/16"} {
		if _, err := store.AddAgentScope(1, "cidr", bad, "test", "agent"); err == nil {
			t.Errorf("B-15 AddAgentScope accepted unbounded CIDR %q", bad)
		} else if !strings.Contains(err.Error(), "网段过宽") {
			t.Errorf("B-15 AddAgentScope(%q) unexpected error: %v", bad, err)
		}
	}
}

// TestF402DBAssetGateEnforcement verifies B-04 (UpsertSubdomain), B-14 (AttachAssetsToTask),
// and B-15 (AddAgentScope) end-to-end against PostgreSQL when configured.
func TestF402DBAssetGateEnforcement(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	as := d.Assets()
	task, err := d.CreateTask("f402-gate-test", "test goal", nil, 0, 0)
	if err != nil {
		t.Fatalf("CreateTask: %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })

	// B-04: UpsertSubdomain with loopback A record must be rejected.
	if _, err := as.UpsertSubdomain(UpsertSubdomainReq{
		Domain:      "f402-b04.example.com",
		RecordType:  "A",
		RecordValue: []string{"127.0.0.1"},
		TaskID:      task.ID,
	}); err == nil {
		t.Fatal("B-04: UpsertSubdomain accepted blocked loopback IP 127.0.0.1")
	}

	// B-15: AddAgentScope must enforce AssetGateRules (block loopback & .gov.cn).
	if _, err := as.AddAgentScope(task.ID, "ip", "127.0.0.1", "test", "agent"); err == nil || !errors.Is(err, ErrTaskAssetInvalid) {
		t.Fatalf("B-15: AddAgentScope(127.0.0.1) err=%v, want ErrTaskAssetInvalid", err)
	}
	if _, err := as.AddAgentScope(task.ID, "root_domain", "agency.gov.cn", "test", "agent"); err == nil || !errors.Is(err, ErrTaskAssetInvalid) {
		t.Fatalf("B-15: AddAgentScope(agency.gov.cn) err=%v, want ErrTaskAssetInvalid", err)
	}

	// B-14: AttachAssetsToTask must enforce AssetGateRules.
	blockedAssetID, err := as.UpsertRootDomain(UpsertRootDomainReq{Domain: "f402-blocked.gov.cn"})
	if err != nil {
		t.Fatalf("UpsertRootDomain: %v", err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM assets WHERE id=$1`, blockedAssetID) })
	if _, err := as.AttachAssetsToTask(task.ID, []int64{blockedAssetID}, "f402 attach test"); err == nil || !errors.Is(err, ErrTaskAssetInvalid) {
		t.Fatalf("B-14: AttachAssetsToTask allowed blocked .gov.cn asset: err=%v", err)
	}
}
