package db

import (
	"testing"
)

// F165 regression: the equivalence shapes that are still allowed after F160, restricted
// to the ones *measured reachable* on this host against a local listener.
//
// Evidence for each must-block row (F165 reachability battery, Go net/http = the client
// ARTEX itself uses; the client-side dialer recorded the addr it was handed, and our
// loopback listener recorded the accepted connection):
//
//	form                     dialer addr handed to Dial   connected to    loopback hit
//	１２７.０.０.１ (U+FF11..)    127.0.0.1:PORT               127.0.0.1      yes
//	127。0。0。1 (U+3002)         127.0.0.1:PORT               127.0.0.1      yes
//	127．0．0．1 (U+FF0E)         127.0.0.1:PORT               127.0.0.1      yes
//	localhost。                    localhost.:PORT             127.0.0.1      yes
//	local<U+200B>host              localhost:PORT              127.0.0.1      yes
//	ⅼocalhost / ⓛocalhost          localhost:PORT              127.0.0.1      yes
//
// Mechanism (Go source, GOROOT/src/net/http/transport.go): canonicalAddr -> idnaASCII ->
// `idna.Lookup.ToASCII`, and request.go's idnaASCII only calls it for non-ASCII input,
// falling back to the original string on error. That single mapping is what turns every
// row above into the plain ASCII name/address before the resolver ever sees it, which is
// why the gate must canonicalise the same way instead of enumerating spellings.
func f165Block() []AssetInterceptRule {
	var out []AssetInterceptRule
	for _, s := range append(append(append([]assetInterceptRuleSeed{}, builtinAssetInterceptRulesV1...), builtinAssetInterceptRulesV2...), builtinAssetInterceptRulesV3...) {
		out = append(out, AssetInterceptRule{Kind: s.kind, Pattern: s.pattern, Enabled: true, Builtin: true})
	}
	return out
}

func f165GateAllowed(t *testing.T, in AssetGateInput) bool {
	t.Helper()
	domains, ips, urls, malformed := AssetGateCandidates(in)
	if malformed {
		return false // EvaluateAssetGateInputs 的口径：畸形整条拒绝
	}
	return EvaluateAssetGate(f165Block(), nil, domains, ips, urls).Allowed
}

// TestF165IDNAEquivalentsReachingLoopbackAreBlocked pins the confirmed gaps.
func TestF165IDNAEquivalentsReachingLoopbackAreBlocked(t *testing.T) {
	mustBlock := []struct {
		name string
		in   AssetGateInput
	}{
		{"全角数字 domain", AssetGateInput{Domain: "\uff11\uff12\uff17.\uff10.\uff10.\uff11"}},
		{"表意句号 domain", AssetGateInput{Domain: "127\u30020\u30020\u30021"}},
		{"全角句号 domain", AssetGateInput{Domain: "127\uff0e0\uff0e0\uff0e1"}},
		{"零宽空格 domain", AssetGateInput{Domain: "local\u200bhost"}},
		{"罗马数字 l domain", AssetGateInput{Domain: "\u217cocalhost"}},
		{"带圈 l domain", AssetGateInput{Domain: "\u24dbocalhost"}},
		{"表意句号尾点 localhost", AssetGateInput{Domain: "localhost\u3002"}},
		{"全角数字 + ASCII 尾点", AssetGateInput{Domain: "\uff11\uff12\uff17.\uff10.\uff10.\uff11."}},
		{"全角数字 IP 字段", AssetGateInput{IP: "\uff11\uff12\uff17.\uff10.\uff10.\uff11"}},
		{"全角数字 ServiceIP", AssetGateInput{ServiceIP: "\uff11\uff12\uff17.\uff10.\uff10.\uff11"}},
		{"全角数字 BoundDomains", AssetGateInput{BoundDomains: []string{"\uff11\uff12\uff17.\uff10.\uff10.\uff11"}}},
		{"URL 全角数字 host", AssetGateInput{URL: "http://\uff11\uff12\uff17.\uff10.\uff10.\uff11/"}},
		{"URL 表意句号 host", AssetGateInput{URL: "http://127\u30020\u30020\u30021/"}},
		{"URL 零宽空格 host", AssetGateInput{URL: "http://local\u200bhost/"}},
		{"URL %编码表意句号 host", AssetGateInput{URL: "http://127%E3%80%820%E3%80%820%E3%80%821/"}},
		{"URL 全角数字 + 端口", AssetGateInput{URL: "http://\uff11\uff12\uff17.\uff10.\uff10.\uff11:8443/admin"}},
		{"URL 全角数字 + userinfo", AssetGateInput{URL: "http://evil.com@\uff11\uff12\uff17.\uff10.\uff10.\uff11/"}},
	}
	for _, c := range mustBlock {
		if f165GateAllowed(t, c.in) {
			t.Errorf("F165：%s（%+v）被放行 —— 客户端实测真的连到回环，闸门必须拦", c.name, c.in)
		}
	}
}

// TestF165IDNAMappingDoesNotOverBlock is the anti-over-block half: the mapping is the
// client's own, so any input the client would treat as an ordinary external name (or
// would refuse altogether) must keep its previous verdict.
func TestF165IDNAMappingDoesNotOverBlock(t *testing.T) {
	mustAllow := []struct {
		name string
		in   AssetGateInput
	}{
		{"普通域名", AssetGateInput{Domain: "example.com"}},
		{"FQDN 绝对名", AssetGateInput{Domain: "example.com."}},
		{"子域", AssetGateInput{Domain: "sub.example.com"}},
		{"含 localhost 子串", AssetGateInput{Domain: "mylocalhost.com"}},
		{"合法 IDN 外部域名", AssetGateInput{Domain: "\u4f8b\u5b50.\u6d4b\u8bd5"}},
		{"合法 IDN URL", AssetGateInput{URL: "https://\u4f8b\u5b50.\u6d4b\u8bd5/path"}},
		{"punycode 域名", AssetGateInput{Domain: "xn--e1afmkfd.xn--p1ai"}},
		{"dead.beef", AssetGateInput{Domain: "dead.beef"}},
		{"RFC1918 10/8", AssetGateInput{Domain: "10.0.0.1"}},
		{"RFC1918 192.168", AssetGateInput{Domain: "192.168.1.1"}},
		{"公网 v4", AssetGateInput{IP: "198.51.100.7"}},
		{"公网 v6", AssetGateInput{IP: "2606:4700::1111"}},
		{"正常 URL", AssetGateInput{URL: "https://example.com/path"}},
		{"URL 路径里的 localhost 词", AssetGateInput{URL: "https://example.com/localhost"}},
		// 下面这些实测【不可达】（客户端解析失败或名字不存在），保持放行：
		{"双尾点 localhost..（实测 no such host）", AssetGateInput{Domain: "localhost.."}},
		{"表意句号双尾点（映射后 localhost.. 仍不可达）", AssetGateInput{Domain: "localhost.\u3002"}},
		{"阿拉伯-印度数字（IDNA 报错，名字不存在）", AssetGateInput{Domain: "\u0661\u0662\u0667.0.0.1"}},
		{"0x0x1（客户端 lookup 失败）", AssetGateInput{Domain: "0x0x1"}},
		{"zone 尾 %（客户端拒绝）", AssetGateInput{Domain: "127.0.0.1%"}},
		{"单斜杠 URL（Go 客户端拒绝：no Host）", AssetGateInput{URL: "http:/127.0.0.1/"}},
		{"三斜杠 URL（Go 客户端拒绝：no Host）", AssetGateInput{URL: "http:///127.0.0.1/"}},
		// F402 (B-03): 反斜杠 authority (`http://127.0.0.1\@evil.com/`) 与无方括号 IPv6
		// (`http://::1/`) 虽被 Go net/http 拒绝，但 curl / Chromium / WHATWG 解析器会归一化
		// 到回环或造成 host 混淆，因此 F402 刻意收紧为阻断（见 f402_asset_gate_test.go）。
		// 子域形态：glibc 解析器把 foo.localhost 当回环，但 Go 走 DNS 且本机不成立。
		// 本次刻意不改（会误伤合法 *.localhost 之外的命名），仅记录事实。
		{"子域 foo.localhost（环境相关，本次不改）", AssetGateInput{Domain: "foo.localhost"}},
	}
	for _, c := range mustAllow {
		if !f165GateAllowed(t, c.in) {
			t.Errorf("F165 误杀：%s（%+v）被拦", c.name, c.in)
		}
	}
}

// TestF165WriteGateAndReviewPathAgree pins the three-copy problem F160 flagged: the
// write gate (AssetGateCandidates) and the post-hoc review of an already-stored asset
// (Asset.interceptCandidates) must reach the same verdict for the same target. If the
// review copy lags, an asset written before the fix stays usable even though a fresh
// write of the same target is now refused.
func TestF165WriteGateAndReviewPathAgree(t *testing.T) {
	targets := []AssetGateInput{
		{Domain: "\uff11\uff12\uff17.\uff10.\uff10.\uff11"},
		{Domain: "127\u30020\u30020\u30021"},
		{Domain: "local\u200bhost"},
		{Domain: "\u217cocalhost"},
		{Domain: "localhost\u3002"},
		{URL: "http://\uff11\uff12\uff17.\uff10.\uff10.\uff11/"},
		{URL: "http://local\u200bhost/"},
		{URL: "http://127%E3%80%820%E3%80%820%E3%80%821/"},
		// 反例：合法目标两侧都必须放行
		{Domain: "example.com"},
		{Domain: "\u4f8b\u5b50.\u6d4b\u8bd5"},
		{URL: "https://example.com/path"},
	}
	block := f165Block()
	for _, in := range targets {
		// 写入闸门
		doms, ips, urls, m := AssetGateCandidates(in)
		writeAllowed := !m && EvaluateAssetGate(block, nil, doms, ips, urls).Allowed
		// 已落库资产复核（同一目标被落库后的形态）
		a := &Asset{Domain: in.Domain, IP: in.IP, URL: in.URL, BoundDomains: in.BoundDomains}
		rdoms, rips, rurls := a.interceptCandidates()
		reviewAllowed := EvaluateAssetGate(block, nil, rdoms, rips, rurls).Allowed
		if writeAllowed != reviewAllowed {
			t.Errorf("F165 两侧判定不一致：%+v write=%v review=%v\n  write候选 dom=%q ips=%q\n  review候选 dom=%q ips=%q",
				in, writeAllowed, reviewAllowed, doms, ips, rdoms, rips)
		}
	}
}

// TestF165IDNACanonicalisationMatchesHTTPClient pins the helper itself to the exact
// behaviour of net/http's idnaASCII, including the two decisions that keep the change
// narrowly scoped: ASCII input is never touched, and a ToASCII error falls back to the
// original string (so IPv6 / zone-id / percent forms behave exactly as before).
func TestF165IDNACanonicalisationMatchesHTTPClient(t *testing.T) {
	same := []string{
		"127.0.0.1", "LOCALHOST", "localhost", "example.com", "dead.beef",
		"::1", "[::1]", "fe80::1%eth0", "127.0.0.1%", "127.0.0.1%00",
		"256.0.0.1", "0x0x1", "a.com", "A.COM", "localhost..",
		// IDNA 拒绝的 rune：必须原样返回（回落到原串），不得被改写
		"localhost\u00a0", "\u0661\u0662\u0667.0.0.1",
	}
	for _, s := range same {
		if got := gateIDNAASCII(s); got != s {
			t.Errorf("gateIDNAASCII(%q) = %q，期望原样返回（不得改写客户端拒绝的写法）", s, got)
		}
	}
	mapped := map[string]string{
		"\uff11\uff12\uff17.\uff10.\uff10.\uff11": "127.0.0.1",
		"127\u30020\u30020\u30021":                "127.0.0.1",
		"127\uff0e0\uff0e0\uff0e1":                "127.0.0.1",
		"localhost\u3002":                         "localhost.",
		"local\u200bhost":                         "localhost",
		"\u217cocalhost":                          "localhost",
		"\u24dbocalhost":                          "localhost",
		"\u4f8b\u5b50.\u6d4b\u8bd5":               "xn--fsqu00a.xn--0zwm56d",
	}
	for in, want := range mapped {
		if got := gateIDNAASCII(in); got != want {
			t.Errorf("gateIDNAASCII(%q) = %q，期望 %q（必须与 net/http 的 idna.Lookup 一致）", in, got, want)
		}
	}
	// 幂等：对已规范化的结果再映射一次不得改变它（canonicalGateHost 与
	// NormalizeURIHostIP 会先后各调一次）。
	for in := range mapped {
		once := gateIDNAASCII(in)
		if twice := gateIDNAASCII(once); twice != once {
			t.Errorf("gateIDNAASCII 非幂等：%q -> %q -> %q", in, once, twice)
		}
	}
}
