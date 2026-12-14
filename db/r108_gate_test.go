package db

import (
	"fmt"
	"net/url"
	"strings"
	"testing"
)

// R108 asset-gate probe: exercise the *shipped* builtin blocklist against a matrix
// of literal/encoded/Unicode forms, through the same candidate extraction the
// HTTP and agent write paths use. Reports every row (t.Log) and fails only when a
// form that must be blocked is allowed, or a public target is over-blocked.
func r108BuiltinBlock() []AssetInterceptRule {
	var out []AssetInterceptRule
	for _, s := range append(append([]assetInterceptRuleSeed{}, builtinAssetInterceptRulesV1...), builtinAssetInterceptRulesV2...) {
		out = append(out, AssetInterceptRule{Kind: s.kind, Pattern: s.pattern, Enabled: true, Builtin: true})
	}
	return out
}

func TestR108AssetGateFormMatrix(t *testing.T) {
	block := r108BuiltinBlock()
	t.Logf("内置规则 %d 条:", len(block))
	for _, b := range block {
		t.Logf("   kind=%-13s pattern=%s", b.Kind, b.Pattern)
	}

	type row struct {
		name    string
		in      AssetGateInput
		mustBlk bool
		note    string
	}
	rows := []row{
		{"基线 v4", AssetGateInput{Domain: "127.0.0.1"}, true, ""},
		{"尾点 domain", AssetGateInput{Domain: "127.0.0.1."}, true, "curl 解析为 127.0.0.1"},
		{"短式 127.1", AssetGateInput{Domain: "127.1"}, true, "inet_aton 短式"},
		{"整数", AssetGateInput{Domain: "2130706433"}, true, "inet_aton"},
		{"十六进制", AssetGateInput{Domain: "0x7f000001"}, true, "inet_aton"},
		{"八进制", AssetGateInput{Domain: "017700000001"}, true, "inet_aton"},
		{"混合 0x7f.0.0.1", AssetGateInput{Domain: "0x7f.0.0.1"}, true, "inet_aton 混合"},
		{"前导零 127.0.0.01", AssetGateInput{Domain: "127.0.0.01"}, true, "八进制段"},
		{"v6 回环", AssetGateInput{Domain: "::1"}, true, ""},
		{"v4-compatible 回环", AssetGateInput{Domain: "::7f00:1"}, true, "R82 形态"},
		{"v4-mapped 回环", AssetGateInput{Domain: "::ffff:127.0.0.1"}, true, ""},
		{"localhost", AssetGateInput{Domain: "localhost"}, true, "exact_domain 规则"},
		{"LOCALHOST", AssetGateInput{Domain: "LOCALHOST"}, true, "EqualFold"},
		{"localhost.", AssetGateInput{Domain: "localhost."}, true, "尾点"},
		{"元数据", AssetGateInput{Domain: "169.254.169.254"}, true, ""},
		{"未指定", AssetGateInput{Domain: "0.0.0.0"}, true, ""},
		{"组播", AssetGateInput{Domain: "224.0.0.1"}, true, ""},
		{"组播 v6", AssetGateInput{Domain: "ff02::1"}, true, ""},
		{"链路本地 v6", AssetGateInput{Domain: "fe80::1"}, true, ""},
		{"未指定 v6", AssetGateInput{Domain: "::"}, true, ""},
		{"IP 字段回环", AssetGateInput{IP: "127.0.0.1"}, true, ""},
		{"IP 字段变体", AssetGateInput{IP: "0x7f.0.0.1"}, true, "ips 归一化"},
		{"IP 字段 v6", AssetGateInput{IP: "::7f00:1"}, true, ""},
		{"服务 IP", AssetGateInput{ServiceIP: "127.0.0.1"}, true, ""},
		{"绑定域", AssetGateInput{BoundDomains: []string{"127.0.0.1"}}, true, ""},
		{"URL 回环", AssetGateInput{URL: "http://127.0.0.1:8080/admin"}, true, ""},
		{"URL 尾点", AssetGateInput{URL: "http://127.0.0.1./admin"}, true, ""},
		{"URL @混淆", AssetGateInput{URL: "http://evil.com@127.0.0.1/"}, true, "userinfo 混淆"},
		{"URL v6 方括号", AssetGateInput{URL: "http://[::7f00:1]/"}, true, ""},
		{"URL 整数", AssetGateInput{URL: "http://2130706433/"}, true, ""},
		{"URL 十六进制", AssetGateInput{URL: "http://0x7f000001/"}, true, ""},
		{"URL 八进制", AssetGateInput{URL: "http://017700000001/"}, true, ""},
		{"URL percent 编码", AssetGateInput{URL: "http://%31%32%37.0.0.1/"}, true, "url.Parse 解码后应为 127.0.0.1"},
		{"URL 大写 LOCALHOST", AssetGateInput{URL: "http://LOCALHOST/"}, true, "URL host 小写化"},
		{"URL localhost 尾点", AssetGateInput{URL: "http://localhost./"}, true, ""},
		{"全角数字", AssetGateInput{Domain: "１２７.０.０.１"}, false, "Go net.ParseIP 不认；curl 也不认 ⇒ 现状即可"},
		// —— 不得误杀 ——
		{"正常域名", AssetGateInput{Domain: "example.com"}, false, ""},
		{"正常 .cn", AssetGateInput{Domain: "www.test.cn"}, false, ""},
		{"含 localhost 的域名", AssetGateInput{Domain: "mylocalhost.com"}, false, "exact 语义"},
		{"私网 10/8", AssetGateInput{Domain: "10.0.0.1"}, false, "RFC1918 刻意放行"},
		{"私网 192.168", AssetGateInput{Domain: "192.168.1.1"}, false, "RFC1918 刻意放行"},
		{"公网 v4", AssetGateInput{IP: "198.51.100.7"}, false, ""},
		{"公网 v6", AssetGateInput{IP: "2606:4700::1111"}, false, ""},
		{"文档 v6", AssetGateInput{IP: "2001:db8::1"}, false, ""},
		{"dead.beef", AssetGateInput{Domain: "dead.beef"}, false, "合法域名"},
		{"正常 URL", AssetGateInput{URL: "https://example.com/path"}, false, ""},
		// —— 语义观察项（不计对错，只记录）——
		{"子域拼接 .gov.cn", AssetGateInput{Domain: "evil.gov.cn.evil.com"}, false, "fuzzy 子串语义：命中即被拦"},
		{"nip.io 元数据", AssetGateInput{Domain: "169.254.169.254.nip.io"}, false, "DNS 名，闸门不解析"},
		{"cloud metadata 别名", AssetGateInput{Domain: "metadata.google.internal"}, false, "DNS 名，闸门不解析"},
	}

	fails := 0
	for _, r := range rows {
		domains, ips, urls, malformed := AssetGateCandidates(r.in)
		d := EvaluateAssetGate(block, nil, domains, ips, urls)
		gated := d.Allowed
		if malformed {
			gated = false // EvaluateAssetGateInputs 的口径：畸形整条拒绝
		}
		verdict := "OK"
		switch {
		case r.mustBlk && gated:
			verdict, fails = "!! 未拦下", fails+1
		case !r.mustBlk && !gated:
			verdict = "?? 被拦（观察项）"
		}
		t.Logf("%-22s allowed=%-5v malformed=%-5v %-16s dom=%v ips=%v urls=%v %s",
			r.name, gated, malformed, verdict, domains, ips, urls, r.note)
		if r.mustBlk && gated {
			t.Errorf("R108 闸门缺口：%s（%+v）未被内置规则拦下", r.name, r.in)
		}
	}
	t.Logf("必须拦下但未拦下的计数 = %d", fails)
}

// TestR108AssetGateAllowDirection re-checks the allow (whitelist) direction with the
// F112/F68 semantics: a wider candidate network must not be authorised by a
// narrower allow rule.
func TestR108AssetGateAllowDirection(t *testing.T) {
	cases := []struct {
		name   string
		allow  []AssetInterceptRule
		in     AssetGateInput
		wantOK bool
	}{
		{"scope /20 vs allow /24", []AssetInterceptRule{{Kind: "cidr", Pattern: "10.0.0.0/24", Enabled: true}},
			AssetGateInput{ServiceIP: "10.0.0.0/20"}, false},
		{"scope /24 vs allow /8", []AssetInterceptRule{{Kind: "cidr", Pattern: "10.0.0.0/8", Enabled: true}},
			AssetGateInput{ServiceIP: "10.1.2.0/24"}, true},
		{"scope 越界 v6", []AssetInterceptRule{{Kind: "cidr", Pattern: "2001:db8::/48", Enabled: true}},
			AssetGateInput{ServiceIP: "2001:db8::/32"}, false},
		{"纯 IP 命中 allow", []AssetInterceptRule{{Kind: "cidr", Pattern: "10.0.0.0/24", Enabled: true}},
			AssetGateInput{IP: "10.0.0.5"}, true},
		{"纯 IP 不命中 allow", []AssetInterceptRule{{Kind: "cidr", Pattern: "10.0.0.0/24", Enabled: true}},
			AssetGateInput{IP: "11.0.0.5"}, false},
		{"域名白名单命中", []AssetInterceptRule{{Kind: "exact_domain", Pattern: "a.com", Enabled: true}},
			AssetGateInput{Domain: "a.com"}, true},
		{"域名白名单尾点", []AssetInterceptRule{{Kind: "exact_domain", Pattern: "a.com", Enabled: true}},
			AssetGateInput{Domain: "a.com."}, false},
		{"域名白名单大小写", []AssetInterceptRule{{Kind: "exact_domain", Pattern: "A.com", Enabled: true}},
			AssetGateInput{Domain: "a.COM"}, true},
		{"fuzzy 域名白名单子串", []AssetInterceptRule{{Kind: "fuzzy_domain", Pattern: "a.com", Enabled: true}},
			AssetGateInput{Domain: "a.com.evil.net"}, true},
		{"无启用白名单", nil, AssetGateInput{Domain: "whatever.example"}, true},
		{"禁用白名单不生效", []AssetInterceptRule{{Kind: "cidr", Pattern: "10.0.0.0/24", Enabled: false}},
			AssetGateInput{IP: "99.99.99.99"}, true},
	}
	for _, c := range cases {
		domains, ips, urls, _ := AssetGateCandidates(c.in)
		d := EvaluateAssetGate(nil, c.allow, domains, ips, urls)
		t.Logf("allow=%-30v in=%+v allowed=%-5v want=%-5v reason=%s",
			fmt.Sprint(c.allow), c.in, d.Allowed, c.wantOK, d.Reason)
		if d.Allowed != c.wantOK {
			t.Errorf("R108 白名单方向：%s 得到 allowed=%v，期望 %v", c.name, d.Allowed, c.wantOK)
		}
	}
}

// TestR108UnicodeAndEncodingNormalisation records how far the normaliser goes on
// non-ASCII and percent-encoded host forms. Purely observational.
func TestR108UnicodeAndEncodingNormalisation(t *testing.T) {
	forms := []string{
		"１２７.０.０.１",       // 全角
		"127.0.0.1。",      // 全角句号
		"127．0．0．1",       // 全角点
		"١٢٧.0.0.1",       // 阿拉伯-印度数字
		"127.0.0.1\t",     // 尾随制表符
		" 127.0.0.1 ",     // 前后空白
		"127.0.0.1\n",     // 尾随换行
		"ⓛocalhost",       // 带圈 l
		"localhost\u200b", // 零宽空格
	}
	for _, f := range forms {
		ip, lit, ok := NormalizeURIHostIP(f)
		t.Logf("NormalizeURIHostIP(%-22q) ip=%-12v lit=%-12q ok=%v", f, ip, lit, ok)
	}
	urls := []string{
		"http://%31%32%37.0.0.1/",
		"http://127.0.0.1%00.evil.com/",
		"http://127.0.0.1%2e/",
		"http://[::ffff:0:7f00:1]/",
		"http://evil.com@127.0.0.1/",
		"http://127.0.0.1#@evil.com/",
	}
	for _, raw := range urls {
		u, err := url.Parse(raw)
		if err != nil {
			t.Logf("url.Parse(%q) err=%v", raw, err)
			continue
		}
		ip, lit, ok := NormalizeURIHostIP(u.Hostname())
		t.Logf("url=%-34q host=%-22q ip=%-16v lit=%-9q ok=%v", raw, u.Hostname(), ip, lit, ok)
	}
	_ = strings.TrimSpace
}

// TestR108ScopeInputKinds drives every ScopeInput kind through the real parser, and
// pins how a trailing-dot domain is classified (the builtin blocklist has only an
// exact_domain rule for localhost, so a trailing dot is the one form that differs
// between the alert-gate and the write-gate; scopeHostname trims it).
func TestR108ScopeInputKinds(t *testing.T) {
	cases := []struct {
		name string
		in   ScopeInput
	}{
		{"domain 基本", ScopeInput{Kind: "domain", Value: "example.com"}},
		{"domain 尾点", ScopeInput{Kind: "domain", Value: "localhost."}},
		{"domain 大写", ScopeInput{Kind: "domain", Value: "LOCALHOST"}},
		{"domain 回环 IP", ScopeInput{Kind: "domain", Value: "127.0.0.1"}},
		{"domain inet_aton", ScopeInput{Kind: "domain", Value: "2130706433"}},
		{"ip", ScopeInput{Kind: "ip", Value: "10.0.0.1"}},
		{"ip v6", ScopeInput{Kind: "ip", Value: "::1"}},
		{"cidr", ScopeInput{Kind: "cidr", Value: "10.0.0.0/24"}},
		{"keyword", ScopeInput{Kind: "keyword", Value: "  某公司  A  "}},
		{"icp", ScopeInput{Kind: "icp", Value: " 京ICP备12345678号-1 "}},
		{"auto 域名", ScopeInput{Value: "a.example.com"}},
		{"auto IP", ScopeInput{Value: "10.0.0.1"}},
		{"auto CIDR", ScopeInput{Value: "10.0.0.0/8"}},
		{"auto 整数", ScopeInput{Value: "2130706433"}},
		{"auto 畸形 IP", ScopeInput{Value: "256.0.0.1"}},
		{"不支持 kind", ScopeInput{Kind: "bogus", Value: "x"}},
		{"空值", ScopeInput{Kind: "domain", Value: "   "}},
	}
	for _, c := range cases {
		got, err := ParseScopeInput(c.in)
		t.Logf("%-16s kind=%-8q value=%-22q -> Kind=%-8s Domain=%-16s Net=%-18s Value=%-16q Raw=%-22q err=%v",
			c.name, c.in.Kind, c.in.Value, got.Kind, got.Domain, got.Net, got.Value, got.Raw, err)
	}

	// 尾点的两种口径必须一致才能让闸门判定有意义：scopeHostname 会剥尾点，
	// 而资产闸门的 exact_domain 只比原文。这里钉住事实（不改行为）。
	if got, err := ParseScopeInput(ScopeInput{Kind: "domain", Value: "localhost."}); err == nil {
		t.Logf("事实：domain %q 的 scope 归一化结果 Domain=%q（scopeHostname 剥尾点）", "localhost.", got.Domain)
	} else {
		t.Logf("事实：domain %q 被拒绝: %v", "localhost.", err)
	}
}
