package db

import "testing"

// F53 回归：domain / root_domain / bound_domains 路径上的「无点纯数字」写法
// （inet_aton 语义下的回环/内网地址，如 2130706433 = 127.0.0.1）必须与 ips 路径
// 一样被归一化并拦下。
//
// 为什么值得单独钉住：R29 实测证明 curl/浏览器按 inet_aton 解析该写法并真的连到
// 127.0.0.1（Go resolver 拒绝它，所以原实现者误判为「到不了真实目标」），而 ARTEX
// 的流量与工具是 curl 语义。修复前 domain="2130706433" 走 POST /api/assets 与
// insert_assets 都能落库，cidr/exact_ip/fuzzy_ip 三条规则全部落空 —— 授权边界
// （禁打回环/内网）被确定性绕过，写入闸门与落库后复核同时失效。
func TestF53DomainNumericHostCannotBypassGate(t *testing.T) {
	loopback := []AssetInterceptRule{rule("cidr", "127.0.0.0/8", true)}
	exact := []AssetInterceptRule{rule("exact_ip", "127.0.0.1", true)}
	fuzzy := []AssetInterceptRule{rule("fuzzy_ip", "127.0.0.1", true)}

	// 1) 写入闸门路径：AssetGateCandidates（server/assets.go、insert_assets 同源）。
	for _, in := range []AssetGateInput{
		{Domain: "2130706433"},
		{BoundDomains: []string{"2130706433"}},
		{Domain: "2130706433", IP: "2130706433"},
	} {
		domains, ips, urls, _ := AssetGateCandidates(in)
		for name, rules := range map[string][]AssetInterceptRule{"cidr": loopback, "exact_ip": exact, "fuzzy_ip": fuzzy} {
			if _, _, ok := MatchAssetInterceptRules(rules, domains, ips, urls); !ok {
				t.Fatalf("%+v: %s 规则未命中（绕过）: domains=%v ips=%v", in, name, domains, ips)
			}
		}
		if d := EvaluateAssetGate(loopback, nil, domains, ips, urls); d.Allowed {
			t.Fatalf("%+v: 完整闸门放行（绕过）: domains=%v ips=%v", in, domains, ips)
		}
	}

	// 2) 落库后复核路径：Asset.interceptCandidates（CheckAssetsIntercept / 引擎取目标）。
	for _, a := range []*Asset{
		{Type: "root_domain", Domain: "2130706433"},
		{Type: "subdomain", Domain: "2130706433"},
		{Type: "ip", Domain: "2130706433"},
		{Type: "root_domain", RootDomain: "2130706433"},
		{Type: "ip", BoundDomains: []string{"2130706433"}},
	} {
		domains, ips, urls := a.interceptCandidates()
		for name, rules := range map[string][]AssetInterceptRule{"cidr": loopback, "exact_ip": exact, "fuzzy_ip": fuzzy} {
			if _, _, ok := MatchAssetInterceptRules(rules, domains, ips, urls); !ok {
				t.Fatalf("%+v: %s 规则未命中（绕过）: domains=%v ips=%v", a, name, domains, ips)
			}
		}
	}

	// 3) 其它 integral 写法在 domain 路径上同样要拦（回归保护，修复前即已如此）。
	for _, host := range []string{"0x7f.0.0.1", "0x7f000001", "0177.0.0.1", "017700000001", "127.1", "127.0.0.1."} {
		domains, ips, _, _ := AssetGateCandidates(AssetGateInput{Domain: host})
		if _, _, ok := MatchAssetInterceptRules(loopback, domains, ips, nil); !ok {
			t.Fatalf("domain=%q 未被 CIDR 127.0.0.0/8 命中: domains=%v ips=%v", host, domains, ips)
		}
	}
	// 整数写法同样要经 domain 路径落到目标网段（3232235777 = 192.168.1.1）。
	domains, ips, _, _ := AssetGateCandidates(AssetGateInput{Domain: "3232235777"})
	if _, _, ok := MatchAssetInterceptRules([]AssetInterceptRule{rule("cidr", "192.168.0.0/16", true)}, domains, ips, nil); !ok {
		t.Fatalf(`domain="3232235777" 未被 CIDR 192.168.0.0/16 命中: ips=%v`, ips)
	}

	// 4) 误伤评估：正常域名与纯数字【主机名】不得产生 IP 候选。
	// 取舍：闸门是授权边界，名为 "12345" 的内网主机名会被 cidr/exact_ip 规则按 IP
	// 判定（"12345" → 0.0.48.57）而可能被拒 —— 这是刻意选择的 fail-closed 代价。
	for _, name := range []string{"ok.example.com", "www.test.cn", "12345.example.com", "1abc", "localhost", "gov.cn", "a.b.c.d.example", "dead.beef"} {
		if got := assetDomainIPCandidates(name); len(got) != 0 {
			t.Fatalf("正常域名 %q 被误判成 IP 候选: %v", name, got)
		}
		domains, ips, _, _ := AssetGateCandidates(AssetGateInput{Domain: name})
		if _, _, ok := MatchAssetInterceptRules(loopback, domains, ips, nil); ok {
			t.Fatalf("正常域名 %q 被 CIDR 127.0.0.0/8 误命中: ips=%v", name, ips)
		}
		found := false
		for _, d := range domains {
			if d == name {
				found = true
			}
		}
		if !found {
			t.Fatalf("域名原文 %q 未保留在域名候选中: %v", name, domains)
		}
	}
	// 正常域名照常被域名规则命中（修复没有破坏域名匹配语义）。
	nd, ni, _, _ := AssetGateCandidates(AssetGateInput{Domain: "www.test.cn", URL: "https://www.test.cn/x"})
	if _, _, ok := MatchAssetInterceptRules([]AssetInterceptRule{rule("fuzzy_domain", ".test.cn", true)}, nd, ni, nil); !ok {
		t.Fatalf("正常域名漏配 fuzzy_domain: domains=%v", nd)
	}
}
