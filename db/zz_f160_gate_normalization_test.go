package db

import (
	"strings"
	"testing"
)

// F160 regression: the five "must be blocked but was allowed" forms R108 measured in
// db/zz_r108_gate_probe_test.go, plus the anti-over-blocking side of each fix.
//
// The R108 probe reports and fails on the whole matrix; this file pins the individual
// decisions so a future edit that reopens one form fails with a named reason, and so
// the deliberate "we refuse to normalise here" choices (over-decoding, whitelist
// trailing dot) are recorded as facts rather than left implicit.

// f160BuiltinBlock is the shipped built-in blocklist, same construction as the R108
// probe: the two seed constants driven through the real matcher.
func f160BuiltinBlock() []AssetInterceptRule {
	var out []AssetInterceptRule
	for _, s := range append(append([]assetInterceptRuleSeed{}, builtinAssetInterceptRulesV1...), builtinAssetInterceptRulesV2...) {
		out = append(out, AssetInterceptRule{Kind: s.kind, Pattern: s.pattern, Enabled: true, Builtin: true})
	}
	return out
}

func f160Allowed(t *testing.T, in AssetGateInput) bool {
	t.Helper()
	domains, ips, urls, malformed := AssetGateCandidates(in)
	if malformed {
		return false // EvaluateAssetGateInputs 的口径：畸形整条拒绝
	}
	return EvaluateAssetGate(f160BuiltinBlock(), nil, domains, ips, urls).Allowed
}

// TestF160R108FiveGapsNowBlocked pins the five forms R108 found allowed=true.
func TestF160R108FiveGapsNowBlocked(t *testing.T) {
	cases := []struct {
		name string
		in   AssetGateInput
		why  string
	}{
		{"尾点 localhost", AssetGateInput{Domain: "localhost."},
			"尾点在 DNS 里只是根域标记：LookupHost(localhost.) == LookupHost(localhost)"},
		{"链路本地 v6", AssetGateInput{Domain: "fe80::1"},
			"fe80::/10 是 IPv6 链路本地段，与已拦的 169.254.0.0/16 对称"},
		{"未指定 v6", AssetGateInput{Domain: "::"},
			"未指定地址，连它等于连本机（Go dial 改写为回环）"},
		{"URL percent 编码", AssetGateInput{URL: "http://%31%32%37.0.0.1/"},
			"host 百分号解码后是 127.0.0.1，curl 实测真的连回环"},
		{"URL localhost 尾点", AssetGateInput{URL: "http://localhost./"},
			"URL host 形态的同一尾点缺口"},
	}
	for _, c := range cases {
		if f160Allowed(t, c.in) {
			t.Errorf("F160：%s（%+v）仍被放行 —— %s", c.name, c.in, c.why)
		}
	}
}

// TestF160BlockDirectionNormalisationCoversVariants drives the *class* of each fix,
// not just the literal R108 reported: an enumeration fix would pass the test above
// and still be bypassable by the next spelling.
func TestF160BlockDirectionNormalisationCoversVariants(t *testing.T) {
	mustBlock := []AssetGateInput{
		// 尾点等价类的其它写法（同一个名字、同一批组合）
		{Domain: "LOCALHOST."},
		{Domain: "localhost. "},
		{Domain: " localhost."},
		{URL: "http://LOCALHOST./x"},
		{URL: "http://localhost.:8080/admin"},
		// 百分号编码 host 的其它形态
		{URL: "http://%6C%6F%63%61%6C%68%6F%73%74/"}, // localhost
		{URL: "http://%31%32%37.0.0.1:8080/admin"},
		{URL: "http://evil.com@%31%32%37.0.0.1/"}, // userinfo 混淆 + 编码
		{URL: "http://%31%32%37.0.0.1./"},         // 编码 + 尾点
		// 链路本地 / 未指定 v6 的其它写法
		{Domain: "fe80::abcd"},
		{Domain: "FE80::1"},
		{URL: "http://[fe80::1]/x"},
		{URL: "http://[fe80::1%25eth0]/x"}, // zone id 不改变地址
		{IP: "fe80::1"},
		{Domain: "0:0:0:0:0:0:0:0"}, // :: 的写全形式
		{URL: "http://[::]/x"},
	}
	for _, in := range mustBlock {
		if f160Allowed(t, in) {
			t.Errorf("F160：%+v 被放行 —— 规范化/规则未覆盖到这一类写法", in)
		}
	}

	mustAllow := []AssetGateInput{
		// 合法域名 / 公网目标不得被这次收紧误伤
		{Domain: "example.com"},
		{Domain: "example.com."}, // 正常 FQDN 绝对名
		{Domain: "sub.example.com"},
		{Domain: "mylocalhost.com"}, // 只是含 localhost 子串，exact 语义必须放行
		{Domain: "fe80.example.com"},
		{Domain: "dead.beef"},
		{Domain: "es.example"},
		{IP: "8.8.8.8"},
		{IP: "198.51.100.7"},
		{IP: "2001:db8::1"},
		{IP: "2606:4700::1111"},
		{URL: "https://example.com/path"},
		{URL: "https://example.com.:443/path"},
		// RFC1918 是既有取舍（内网是渗透测试合法目标），本次改动不得改变它
		{Domain: "10.0.0.1"},
		{Domain: "192.168.1.1"},
		// 双重编码：curl 实测 "Bad hostname"（解一次得字面量 %31%32%37.0.0.1，解析不了），
		// 循环解码会把一个客户端连不上的串判成 127.0.0.1 —— 那是误杀。见 decodePercentEscapes。
		{URL: "http://%2531%2532%2537.0.0.1/"},
	}
	for _, in := range mustAllow {
		if !f160Allowed(t, in) {
			t.Errorf("F160：正常目标 %+v 被误拦", in)
		}
	}
}

// TestF160DoubleTrailingDotIsNotAResolvableName records the boundary of the
// one-dot rule: `localhost..` is NOT the same name as `localhost`.
//
// Measured: net.LookupHost("localhost..") -> "no such host" (empty), while
// LookupHost("localhost.") -> [127.0.0.1 ::1]. A client cannot reach loopback
// through the double-dot form, so refusing it would be an over-block with no
// security value, and stripping dots in a loop would be the enumeration-style
// "keep normalising until something matches" mistake. Only one dot is stripped.
func TestF160DoubleTrailingDotIsNotAResolvableName(t *testing.T) {
	if gateHostEqual("localhost..", "localhost") {
		t.Error("只应剥一个尾点：localhost.. 不得等价于 localhost")
	}
	if !gateHostEqual("localhost.", "localhost") {
		t.Error("localhost. 必须等价于 localhost（DNS 根域标记语义）")
	}
	// 因此它不落进内置 exact_domain 规则 —— 钉住事实，避免日后被当成"漏拦"。
	if !f160Allowed(t, AssetGateInput{Domain: "localhost.."}) {
		t.Log("localhost.. 现在被拦（若是有意收紧，请同时更新本断言与注释）")
	}
	// 但畸形 IP 的尾点写法仍然必须整条拒绝：256.0.0.1. 与 256.0.0.1 同类。
	if _, _, _, m := AssetGateCandidates(AssetGateInput{Domain: "256.0.0.1."}); !m {
		t.Error("256.0.0.1. 未置 malformed —— 尾点不得成为逃出 malformed 判定的旁路")
	}
}

// TestF160DoubleEncodingIsNotDecodedRepeatedly records the deliberate stop at one
// decode pass, so "why isn't %2531 blocked?" is answered by a pinned fact.
func TestF160DoubleEncodingIsNotDecodedRepeatedly(t *testing.T) {
	// 一次解码：%31%32%37.0.0.1 -> 127.0.0.1（客户端真的连得上 ⇒ 必须拦）
	if got, ok := decodePercentEscapes("%31%32%37.0.0.1"); !ok || got != "127.0.0.1" {
		t.Fatalf("decodePercentEscapes 一次解码 = %q/%v, want 127.0.0.1/true", got, ok)
	}
	// 双重编码：解一次得字面量 %31%32%37.0.0.1，不是 IP，也不该再解一次
	if got, ok := decodePercentEscapes("%2531%2532%2537.0.0.1"); !ok || got != "%31%32%37.0.0.1" {
		t.Fatalf("decodePercentEscapes 双重编码 = %q/%v, want 字面量 %%31%%32%%37.0.0.1", got, ok)
	}
	// 畸形转义序列：报告失败（由调用方按畸形整条拒绝），不静默丢弃
	for _, bad := range []string{"%3", "%zz", "abc%", "%G1"} {
		if _, ok := decodePercentEscapes(bad); ok {
			t.Errorf("decodePercentEscapes(%q) ok=true，畸形转义必须报告失败", bad)
		}
	}
}

// TestF160AllowDirectionStaysFailClosed pins the intentional asymmetry: the
// whitelist keeps its literal comparison, because for allow "hit" means grant.
func TestF160AllowDirectionStaysFailClosed(t *testing.T) {
	allow := []AssetInterceptRule{{Kind: "exact_domain", Pattern: "a.com", Enabled: true}}
	hit := func(domain string) bool {
		domains, ips, urls, _ := AssetGateCandidates(AssetGateInput{Domain: domain})
		return EvaluateAssetGate(nil, allow, domains, ips, urls).Allowed
	}
	if !hit("a.com") {
		t.Error("白名单 a.com 未放行 a.com")
	}
	if !hit("A.COM") {
		t.Error("白名单域名比较必须保持大小写不敏感")
	}
	// 未在白名单里写出的等价写法：拒绝（宁可少授权），不得因为 block 方向的规范化被放行
	if hit("a.com.") {
		t.Error("白名单方向不得因尾点规范化而放行 a.com. —— allow 命中即授权，必须保守")
	}

	// 拦截方向必须是另一套结论（R108 缺口 1 的原始形态）
	block := []AssetInterceptRule{{Kind: "exact_domain", Pattern: "a.com", Enabled: true}}
	domains, ips, urls, _ := AssetGateCandidates(AssetGateInput{Domain: "a.com."})
	if EvaluateAssetGate(block, nil, domains, ips, urls).Allowed {
		t.Error("拦截方向漏掉尾点等价写法 —— R108 缺口 1 回来了")
	}
}

// TestF160R107VectorStillRejected re-verifies R107's "15/15 绕过向量全被拒" claim
// independently, plus its 3/3 control targets, against the current code.
func TestF160R107VectorStillRejected(t *testing.T) {
	// R107 报的 15 条向量（原文照抄）
	vectors := []AssetGateInput{
		{Domain: "127.0.0.1"},
		{URL: "http://127.0.0.1/"},
		{Domain: "2130706433"},
		{URL: "http://2130706433/secret"},
		{Domain: "::1"},
		{Domain: "0:0:0:0:0:0:0:1"},
		{Domain: "localhost"},
		{Domain: "169.254.169.254"},
		{Domain: "0.0.0.0"},
		{Domain: "224.0.0.1"},
		{Domain: "ff00::1"},
		{Domain: "evil.gov.cn"},
		{Domain: "a.edu.cn"},
		{Domain: "exam.gov"},
		{Domain: "x.edu"},
	}
	for _, in := range vectors {
		if f160Allowed(t, in) {
			t.Errorf("R107 曾实测被拒的向量 %+v 现在被放行 —— 回归", in)
		}
	}
	// R107 报的 3 条对照放行目标
	for _, in := range []AssetGateInput{
		{Domain: "example.com"},
		{URL: "http://example.com/"},
		{IP: "8.8.8.8"},
	} {
		if !f160Allowed(t, in) {
			t.Errorf("R107 的对照目标 %+v 现在被拦 —— 误杀", in)
		}
	}
}

// TestF160BuiltinIPv6LinkLocalSeed pins the one row that had to be a *rule* rather
// than a matcher normalisation: link-locality is a property of the address, so with
// no rule in the table there is nothing for the matcher to compare against.
func TestF160BuiltinIPv6LinkLocalSeed(t *testing.T) {
	// 两条投递路径（全新库的 v2 种子、老库的 v3 迁移）必须是同一行，不能各自漂移。
	foundV2 := false
	for _, s := range builtinAssetInterceptRulesV2 {
		if s.kind == "cidr" && s.pattern == "fe80::/10" {
			foundV2 = true
		}
	}
	if !foundV2 {
		t.Error("v2 种子缺少 fe80::/10：全新部署的 IPv6 链路本地闸门不成立")
	}
	if len(builtinAssetInterceptRulesV3) == 0 {
		t.Fatal("v3 迁移种子为空：已启动过的库（v2 标记已 done）永远收不到这一行")
	}
	if len(builtinAssetInterceptRulesV3) != 1 ||
		builtinAssetInterceptRulesV3[0].kind != "cidr" ||
		builtinAssetInterceptRulesV3[0].pattern != "fe80::/10" {
		t.Errorf("v3 迁移种子内容 = %+v, want 仅一条 cidr fe80::/10", builtinAssetInterceptRulesV3)
	}
	// schema.sql 侧（裸 psql 初始化）必须也带这一行 —— 否则两条初始化路径的规则集不同。
	// schemaSQL 是 //go:embed 进来的同一份文件，断言的就是启动时真正执行的文本。
	if !strings.Contains(schemaSQL, "'fe80::/10'") {
		t.Error("db/schema.sql 未包含 fe80::/10 内置规则")
	}
	// 规则必须真的能拦住整个 fe80::/10，而不只是 fe80::1 这一个地址。
	block := []AssetInterceptRule{{Kind: "cidr", Pattern: "fe80::/10", Enabled: true}}
	for _, addr := range []string{"fe80::1", "fe80::abcd", "febf::1", "fe80:0:0:0:1:2:3:4"} {
		if d := EvaluateAssetGate(block, nil, nil, []string{addr}, nil); d.Allowed {
			t.Errorf("fe80::/10 未拦住 %s", addr)
		}
	}
	// 相邻段不得被卷进来（fec0::/10 是已弃用的 site-local，不在 fe80::/10 内）。
	for _, addr := range []string{"fec0::1", "2001:db8::1", "fe00::1"} {
		if d := EvaluateAssetGate(block, nil, nil, []string{addr}, nil); !d.Allowed {
			t.Errorf("fe80::/10 误拦了段外地址 %s", addr)
		}
	}
}
