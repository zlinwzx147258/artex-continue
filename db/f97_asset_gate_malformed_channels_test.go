package db

import "testing"

// F97 · R55 §2.3 回归：畸形 host 只在 URL 通道整条拒绝，domain / ip 通道静默丢弃后放行。
//
// R55 实测：
//
//	domain="256.0.0.1" / "1.2.3.4.5" / "0x0x1"、ip="99999999999999999999999"
//	→ malformed=false、无 IP 候选、**闸门放行**
//
// 即 F84 承诺的「畸形写法整条拒绝」在 domain / ip / service_ip 三条通道上等于不存在，
// CIDR / 精确 IP 规则对它们完全不生效。F84 只给 URL host 那条通道置了 malformed。
//
// 本组改前实测（对照见 TestF97MalformedChannelParityBeforeAfter）：
//
//	{Domain:"256.0.0.1"}                     malformed=false allowed=true
//	{Domain:"1.2.3.4.5"}                     malformed=false allowed=true
//	{IP:"99999999999999999999999"}           malformed=false allowed=true
//	{URL:"http://256.0.0.1/x"}               malformed=true  allowed=false  ← 只有它被拦
//
// 误伤边界：判据来自 NormalizeURIHostIP 自身（「疑似 IPv4 外形却解析失败」），
// 不是「长数字串」之类的启发式，所以正常域名照常按域名处理。
func TestF97MalformedSpellingsRejectedOnEveryChannel(t *testing.T) {
	// R55 点名的写法。
	spellings := []string{
		"256.0.0.1",
		"1.2.3.4.5",
		"0x0x1",
		"99999999999999999999999",
	}
	// R55 未列、但与 URL 通道实测同类的写法（F84 的测试已把 "0x1fffffff00" 钉在 URL 通道）。
	extra := []string{"0x1fffffff00", "256.0.0.1."}

	for _, s := range append(append([]string{}, spellings...), extra...) {
		wantMalformed := s != "0x0x1" // 0x0x1 连外形都不是 IP（见下方专门断言）
		for _, ch := range []struct {
			name  string
			input AssetGateInput
		}{
			{"domain", AssetGateInput{Domain: s}},
			{"ip", AssetGateInput{IP: s}},
			{"service_ip", AssetGateInput{ServiceIP: s}},
			{"bound_domains", AssetGateInput{BoundDomains: []string{s}}},
			{"url host", AssetGateInput{URL: "http://" + s + "/x"}},
		} {
			_, _, _, malformed := AssetGateCandidates(ch.input)
			_ = wantMalformed
			// 判据不是「我们的期望」，而是「与 URL 通道逐字一致」：URL 通道是 F84 已
			// 修好的基准，四条通道必须同结论。
			_, _, _, urlMalformed := AssetGateCandidates(AssetGateInput{URL: "http://" + s + "/x"})
			if malformed != urlMalformed {
				t.Errorf("%s 通道与 URL 通道判定不一致: %q malformed=%v，URL=%v",
					ch.name, s, malformed, urlMalformed)
			}
			if urlMalformed {
				if d, idx := EvaluateAssetGateInputs(nil, nil, []AssetGateInput{ch.input}); d.Allowed || idx != 0 {
					t.Errorf("%s=%q 应整条拒绝，实际 allowed=%v idx=%d", ch.name, s, d.Allowed, idx)
				}
			}
		}
	}

	// 明确钉住修复后的实际判据（避免上面的一致性断言退化成「两边都放行」）。
	for _, s := range []string{"256.0.0.1", "1.2.3.4.5", "99999999999999999999999", "0x1fffffff00", "256.0.0.1."} {
		if _, _, _, m := AssetGateCandidates(AssetGateInput{Domain: s}); !m {
			t.Errorf("domain=%q 应置 malformed（R55 §2.3 的核心缺陷）", s)
		}
		if _, _, _, m := AssetGateCandidates(AssetGateInput{IP: s}); !m {
			t.Errorf("ip=%q 应置 malformed", s)
		}
		d, _ := EvaluateAssetGateInputs(nil, nil, []AssetGateInput{{Domain: s}})
		if d.Allowed {
			t.Errorf("domain=%q 在空规则集下仍被放行", s)
		}
		if d.Reason != MalformedAssetTargetReason {
			t.Errorf("domain=%q 的拒绝原因应是畸形目标，实际 %q", s, d.Reason)
		}
	}

	// 批量：在下标处整条拒绝（调用方依赖 idx 指出是哪一条资产）。
	items := []AssetGateInput{
		{Domain: "ok.example.com"},
		{IP: "1.2.3.4.5"},
		{Domain: "also.example.com"},
	}
	if d, idx := EvaluateAssetGateInputs(nil, nil, items); d.Allowed || idx != 1 {
		t.Errorf("批量判定应在下标 1 整条拒绝，实际 allowed=%v idx=%d", d.Allowed, idx)
	}
}

// TestF97MalformedFixDoesNotOverReject 是上一条的反向约束：正常域名 / 正常 IP /
// 变体写法（能被 inet_aton 正确解析的那些）必须继续放行，否则闸门会把合法资产全挡掉。
func TestF97MalformedFixDoesNotOverReject(t *testing.T) {
	allowed := []AssetGateInput{
		{Domain: "example.com"},
		{Domain: "sub.example.com"},
		{Domain: "deep.nested.example.co.uk"},
		{Domain: "localhost"},
		{Domain: "my-256.0.0.1-host"}, // 含点分数字但整体是域名
		{Domain: "dead.beef"},         // 十六进制外形但是合法域名
		{Domain: "face.book"},
		{Domain: "xn--fiq228c.cn"}, // IDN punycode
		{Domain: "0x7f.0.0.1"},     // 合法 inet_aton 变体 → 归一化为 127.0.0.1
		{Domain: "2130706433"},     // 单标签整数 → 归一化为 127.0.0.1
		{IP: "198.51.100.7"},
		{IP: "127.0.0.1"},
		{IP: "2001:db8::1"},
		{ServiceIP: "10.0.0.1"},
		{URL: "https://example.com/x"},
		{URL: "http://0x7f.0.0.1/x"},
	}
	for _, it := range allowed {
		if _, _, _, m := AssetGateCandidates(it); m {
			t.Errorf("%+v 被误判为畸形（正常输入必须放行）", it)
		}
		if d, idx := EvaluateAssetGateInputs(nil, nil, []AssetGateInput{it}); !d.Allowed || idx != -1 {
			t.Errorf("%+v 被误拒: allowed=%v idx=%d reason=%q", it, d.Allowed, idx, d.Reason)
		}
	}

	// 变体写法仍必须真正参与 IP 匹配（不能因为本次改动丢掉归一化候选）。
	if _, ips, _, _ := AssetGateCandidates(AssetGateInput{Domain: "0x7f.0.0.1"}); len(ips) == 0 || ips[0] != "127.0.0.1" {
		t.Errorf("domain 的 inet_aton 变体应产出规范 IP 候选，实际 ips=%v", ips)
	}
	if _, ips, _, _ := AssetGateCandidates(AssetGateInput{IP: "0177.0.0.1"}); len(ips) == 0 {
		t.Errorf("ip 通道原文应保留为候选，实际 ips=%v", ips)
	}

	// 真实拦截规则仍按其自身原因拒绝（畸形提示不能顶掉规则原因）。
	d, _ := EvaluateAssetGateInputs([]AssetInterceptRule{rule("cidr", "127.0.0.0/8", true)}, nil,
		[]AssetGateInput{{Domain: "0x7f.0.0.1"}})
	if d.Allowed {
		t.Fatal("变体写法的回环地址应被 CIDR 规则拦下")
	}
	if d.Reason == MalformedAssetTargetReason {
		t.Fatal("命中拦截规则的原因不能被畸形提示顶掉")
	}
}

// TestF97MalformedChannelParityBeforeAfter 固化「修复前 → 修复后」的对照矩阵。
//
// 修复前的实测值（本组改前独立复现，逐字记录在报告里）：
//
//	{Domain:"256.0.0.1"}            malformed=false allowed=true
//	{Domain:"1.2.3.4.5"}            malformed=false allowed=true
//	{IP:"99999999999999999999999"}  malformed=false allowed=true
//	{Domain:"99999999999999999999999"} malformed=false allowed=true
//	{URL:"http://256.0.0.1/x"}      malformed=true  allowed=false
//
// 修复后前四行必须与第五行同结论。0x0x1 单列：它连「疑似 IPv4 外形」都不是
// （legacyIPv4PartShape 对 "0x0x1" 为假），所以它**在 URL 通道同样**是
// malformed=false —— 本组不做超出 F84 基准的加强，只把四条通道拉平。
func TestF97MalformedChannelParityBeforeAfter(t *testing.T) {
	type row struct {
		label string
		input AssetGateInput
	}
	rows := []row{
		{`domain="256.0.0.1"`, AssetGateInput{Domain: "256.0.0.1"}},
		{`domain="1.2.3.4.5"`, AssetGateInput{Domain: "1.2.3.4.5"}},
		{`ip="99999999999999999999999"`, AssetGateInput{IP: "99999999999999999999999"}},
		{`domain="99999999999999999999999"`, AssetGateInput{Domain: "99999999999999999999999"}},
		{`url="http://256.0.0.1/x"（F84 基准，一直是 true）`, AssetGateInput{URL: "http://256.0.0.1/x"}},
	}
	for _, r := range rows {
		_, _, _, m := AssetGateCandidates(r.input)
		d, _ := EvaluateAssetGateInputs(nil, nil, []AssetGateInput{r.input})
		if !m || d.Allowed {
			t.Errorf("%s: 修复后应 malformed=true 且整条拒绝，实际 malformed=%v allowed=%v", r.label, m, d.Allowed)
		}
	}
	// 基准行之外，URL 通道与 domain 通道必须一致（本次修复的全部内容）。
	for _, s := range []string{"256.0.0.1", "1.2.3.4.5", "0x0x1", "0x1fffffff00", "99999999999999999999999", "example.com", "dead.beef", "0177.0.0.1"} {
		_, _, _, mu := AssetGateCandidates(AssetGateInput{URL: "http://" + s + "/x"})
		_, _, _, md := AssetGateCandidates(AssetGateInput{Domain: s})
		_, _, _, mi := AssetGateCandidates(AssetGateInput{IP: s})
		if !(mu == md && md == mi) {
			t.Errorf("%q 三通道不一致: url=%v domain=%v ip=%v", s, mu, md, mi)
		}
	}
}
