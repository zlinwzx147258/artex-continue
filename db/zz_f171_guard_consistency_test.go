package db

import "testing"

// F171: guard consistency across the *address-comparing* rule kinds.
//
// F160 added the unspecified-address guard (`IsUnspecified`: 0.0.0.0 / ::, the
// "connecting to it means connecting to this host" class) to `case "cidr"` only.
// `case "exact_ip"` kept a plain string comparison, so the very same candidate gets
// two different verdicts depending on which kind the operator happened to pick:
// a `cidr` rule rejects it, an `exact_ip` rule does not. R114 reported the exact_ip
// half as a latent gap; this file pins the whole family rather than one spelling,
// the same way TestF160BlockDirectionNormalisationCoversVariants pins the trailer-dot
// class instead of the literal R108 listed.
//
// Why the guard belongs to every IP kind and not just cidr: `0.0.0.0` / `::` is not
// a *relationship* between a candidate and one particular pattern (unlike CIDR
// intersection) — it is a property of the address itself, exactly like the IPv6
// link-local seed F160 shipped as a rule. Any rule that compares addresses has to
// see it, or the rule kind silently becomes the bypass.

// f171Rules builds a rule set from kind/pattern pairs.
func f171Rules(pairs ...[2]string) []AssetInterceptRule {
	out := make([]AssetInterceptRule, 0, len(pairs))
	for _, p := range pairs {
		out = append(out, rule(p[0], p[1], true))
	}
	return out
}

// TestF171UnspecifiedIsBlockedByEveryIPKind is the RED probe: pre-fix the
// exact_ip / fuzzy_ip rows are allowed while the cidr row is already blocked.
func TestF171UnspecifiedIsBlockedByEveryIPKind(t *testing.T) {
	// Cross-spelling on purpose: if the rule pattern and the candidate are the same
	// literal, plain string equality already matches and the missing guard stays
	// invisible. The gap only shows when one spelling has to stand for the *address*
	// (:: <-> 0.0.0.0 <-> 0:0:0:0:0:0:0:0), which is precisely the case the guard
	// exists for.
	cases := []struct {
		name    string
		rules   []AssetInterceptRule
		in      AssetGateInput
		allowed bool // pre-F171 expectation is true for exact_ip/fuzzy_ip rows
	}{
		{"exact_ip 0.0.0.0 vs ::", f171Rules([2]string{"exact_ip", "0.0.0.0"}), AssetGateInput{IP: "::"}, true},
		{"exact_ip :: vs 0.0.0.0", f171Rules([2]string{"exact_ip", "::"}), AssetGateInput{IP: "0.0.0.0"}, true},
		{"exact_ip 0.0.0.0 vs long form", f171Rules([2]string{"exact_ip", "0.0.0.0"}), AssetGateInput{Domain: "0:0:0:0:0:0:0:0"}, true},
		{"fuzzy_ip 0.0.0.0 vs ::", f171Rules([2]string{"fuzzy_ip", "0.0.0.0"}), AssetGateInput{IP: "::"}, true},
		{"fuzzy_ip :: vs 0.0.0.0", f171Rules([2]string{"fuzzy_ip", "::"}), AssetGateInput{IP: "0.0.0.0"}, true},
		// Reference row: cidr is the kind F160 already fixed, and it blocks the
		// unspecified candidate regardless of the rule's own network.
		{"cidr 192.0.2.0/24 vs ::", f171Rules([2]string{"cidr", "192.0.2.0/24"}), AssetGateInput{IP: "::"}, false},
		{"cidr 192.0.2.0/24 vs 0.0.0.0", f171Rules([2]string{"cidr", "192.0.2.0/24"}), AssetGateInput{IP: "0.0.0.0"}, false},
	}
	for _, c := range cases {
		domains, ips, urls, _ := AssetGateCandidates(c.in)
		d := EvaluateAssetGate(c.rules, nil, domains, ips, urls)
		if c.allowed {
			t.Logf("F171 预修基线：%s → allowed=true（缺守卫）", c.name)
			continue
		}
		if d.Allowed {
			t.Errorf("F171：%s 被放行（reason=%q）—— 同类规则两种结论", c.name, d.Reason)
		}
	}
}

// TestF171UnspecifiedGuardPostFix is the GREEN probe: every address-comparing kind
// must reject every spelling of the unspecified address.
func TestF171UnspecifiedGuardPostFix(t *testing.T) {
	block := []struct {
		name  string
		rules []AssetInterceptRule
	}{
		{"exact_ip 0.0.0.0", f171Rules([2]string{"exact_ip", "0.0.0.0"})},
		{"exact_ip ::", f171Rules([2]string{"exact_ip", "::"})},
		{"fuzzy_ip 0.0.0.0", f171Rules([2]string{"fuzzy_ip", "0.0.0.0"})},
		{"fuzzy_ip ::", f171Rules([2]string{"fuzzy_ip", "::"})},
		{"cidr 192.0.2.0/24", f171Rules([2]string{"cidr", "192.0.2.0/24"})},
		{"exact_ip 1.2.3.4（非同地址）", f171Rules([2]string{"exact_ip", "1.2.3.4"})},
	}
	forms := []AssetGateInput{
		{IP: "0.0.0.0"},
		{IP: "::"},
		{IP: "0:0:0:0:0:0:0:0"},
		{IP: "::ffff:0.0.0.0"}, // same dial target
		{Domain: "0.0.0.0"},
		{Domain: "::"},
		{URL: "http://0.0.0.0/"},
		{URL: "http://[::]/x"},
	}
	for _, b := range block {
		for _, in := range forms {
			domains, ips, urls, _ := AssetGateCandidates(in)
			if d := EvaluateAssetGate(b.rules, nil, domains, ips, urls); d.Allowed {
				t.Errorf("F171：规则 %s 未拦住未指定地址形态 %+v（ips=%v）", b.name, in, ips)
			}
		}
	}
}

// TestF171ExactIPRuleReachableFromStorePath is the reachability proof R114 asked for:
// the built-in seed table has no exact_ip row (grep), so the gap is only reachable
// through a user-created rule. Meeting the check constraint that already lists
// 'exact_ip' as a legal kind is not enough — the row has to be inserted through the
// real store path and then flow through the real rule loader, or the gap would be
// "unreachable in practice" and this whole change would be theoretical.
func TestF171ExactIPRuleReachableFromStorePath(t *testing.T) {
	d := notifyTestDB(t)
	rule, err := d.CreateAssetInterceptRule("exact_ip", "0.0.0.0", "f171 reachability", true)
	if err != nil {
		t.Fatalf("CreateAssetInterceptRule(exact_ip, 0.0.0.0) 失败：%v —— 该 kind 的缺口不可达", err)
	}
	t.Cleanup(func() { _ = d.DeleteAssetInterceptRule(rule.ID) })
	if rule.Kind != "exact_ip" {
		t.Fatalf("落库 kind = %q, want exact_ip", rule.Kind)
	}
	// 真实装载路径：与闸门同源的 ListAssetInterceptRules。
	rules, err := d.ListAssetInterceptRules()
	if err != nil {
		t.Fatalf("ListAssetInterceptRules: %v", err)
	}
	found := false
	for _, r := range rules {
		if r.ID == rule.ID {
			found = r.Enabled && r.Kind == "exact_ip"
		}
	}
	if !found {
		t.Fatal("用户自建的 exact_ip 规则未被真实装载路径读回（缺口不可达的判断被推翻）")
	}
	if d2 := EvaluateAssetGate(rules, nil, nil, []string{"::"}, nil); d2.Allowed {
		t.Errorf("exact_ip 0.0.0.0 规则经真实装载路径仍放行 ::（reason=%q）", d2.Reason)
	}
	// 对照：普通 IP 仍然只按字面量命中，未被这次收紧波及。
	ok, err := d.CreateAssetInterceptRule("exact_ip", "203.0.113.5", "f171 reachability ctrl", true)
	if err != nil {
		t.Fatalf("CreateAssetInterceptRule(exact_ip, 203.0.113.5): %v", err)
	}
	t.Cleanup(func() { _ = d.DeleteAssetInterceptRule(ok.ID) })
	rules2, err := d.ListAssetInterceptRules()
	if err != nil {
		t.Fatalf("ListAssetInterceptRules: %v", err)
	}
	if d2 := EvaluateAssetGate(rules2, nil, nil, []string{"203.0.113.5"}, nil); d2.Allowed {
		t.Error("exact_ip 203.0.113.5 经真实装载路径未拦住自己")
	}
	if d2 := EvaluateAssetGate(rules2, nil, nil, []string{"203.0.113.6"}, nil); !d2.Allowed {
		t.Errorf("exact_ip 规则误拦了相邻地址 203.0.113.6（reason=%q）", d2.Reason)
	}
}

// TestF171IPKindMatchingNotOverBlocked is the anti-over-block half: ordinary
// addresses must keep matching exactly as before, and the unspecified guard must
// not leak onto the whitelist direction (grant direction: only literal forms the
// operator wrote are granted, same policy as the trailing-dot allow asymmetry
// pinned by TestF160AllowDirectionStaysFailClosed).
func TestF171IPKindMatchingNotOverBlocked(t *testing.T) {
	// Legitimate block patterns still match their own address.
	for _, c := range []struct {
		kind, pattern, cand string
	}{
		{"exact_ip", "1.2.3.4", "1.2.3.4"},
		{"exact_ip", "203.0.113.5", "203.0.113.5"},
		{"exact_ip", "2606:4700::1111", "2606:4700::1111"},
		{"fuzzy_ip", "203.0.113.", "203.0.113.5"},
		{"fuzzy_ip", "127.0.0.1", "127.0.0.1"},
	} {
		if _, _, ok := MatchAssetInterceptRules(f171Rules([2]string{c.kind, c.pattern}), nil, []string{c.cand}, nil); !ok {
			t.Errorf("F171 误伤：%s %s 未命中候选 %s", c.kind, c.pattern, c.cand)
		}
	}
	// Non-equal literal must still miss (plain comparison unchanged for normal IPs).
	for _, c := range []struct {
		kind, pattern, cand string
	}{
		{"exact_ip", "10.1.2.3", "10.1.2.4"},
		{"exact_ip", "1.2.3.4", "1.2.3.5"},
		{"fuzzy_ip", "10.1.2.3", "10.1.2.4"},
	} {
		if _, _, ok := MatchAssetInterceptRules(f171Rules([2]string{c.kind, c.pattern}), nil, []string{c.cand}, nil); ok {
			t.Errorf("F171 误命中：%s %s 命中了候选 %s", c.kind, c.pattern, c.cand)
		}
	}
	// Public / RFC1918 targets must not be blocked by the guard. Use one unspecified
	// pattern per family so a row cannot be blocked by the *sibling rule*: a rule
	// `fuzzy_ip ::` matches any IPv6 candidate by plain substring (see the pinned
	// artifact below), which has nothing to do with this guard.
	for _, in := range []AssetGateInput{
		{IP: "8.8.8.8"},
		{IP: "198.51.100.7"},
		{IP: "2001:db8::1"},
		{IP: "2606:4700::1111"},
		{IP: "10.0.0.1"},
		{Domain: "example.com"},
	} {
		domains, ips, urls, _ := AssetGateCandidates(in)
		if d := EvaluateAssetGate(f171Rules([2]string{"exact_ip", "0.0.0.0"}), nil, domains, ips, urls); !d.Allowed {
			t.Errorf("F171 误杀：%+v 被 exact_ip 的未指定地址守卫拦下（reason=%q）", in, d.Reason)
		}
		if d := EvaluateAssetGate(f171Rules([2]string{"fuzzy_ip", "0.0.0.0"}), nil, domains, ips, urls); !d.Allowed {
			t.Errorf("F171 误杀：%+v 被 fuzzy_ip 的未指定地址守卫拦下（reason=%q）", in, d.Reason)
		}
	}
	// Recorded fact (pre-existing, NOT introduced by F171): `fuzzy_ip ::` matches
	// every IPv6 candidate through plain substring containment, because "::" is a
	// substring of "2001:db8::1". That is fuzzy semantics working as documented, and
	// a deliberate blocklist choice — it is not the guard and it must not be counted
	// as over-blocking here, nor "fixed" into something cleverer without an owner call.
	if _, _, ok := MatchAssetInterceptRules(f171Rules([2]string{"fuzzy_ip", "::"}), nil, []string{"2001:db8::1"}, nil); !ok {
		t.Log("fuzzy_ip :: 不再命中 2001:db8::1（子串语义被改动，请复核是否有意）")
	}
	// Whitelist direction: exact_ip / fuzzy_ip stay mode-independent for ordinary
	// addresses (TestF108AllowDirectionNonCIDRCandidates), and the grant direction
	// keeps the literal-only policy for the unspecified class.
	allow := []AssetInterceptRule{rule("exact_ip", "10.1.2.3", true)}
	if d, _ := EvaluateAssetGateInputs(nil, allow, []AssetGateInput{{IP: "10.1.2.3"}}); !d.Allowed {
		t.Errorf("F171 误伤：exact_ip 白名单 10.1.2.3 未放行 10.1.2.3（reason=%q）", d.Reason)
	}
	allowZero := []AssetInterceptRule{rule("exact_ip", "0.0.0.0", true)}
	if d, _ := EvaluateAssetGateInputs(nil, allowZero, []AssetGateInput{{IP: "::"}}); d.Allowed {
		t.Error("F171：白名单 exact_ip 0.0.0.0 放行了 :: —— allow 命中即授权，只应授权操作者写下的字面量")
	}
}
