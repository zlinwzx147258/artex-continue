package db

import (
	"testing"
)

// F136 regression: the built-in asset blocklist must cover address ranges, not
// just government/education domains.
//
// Why this test exists: the gate reads its rules *only* from
// asset_intercept_rules, and the seed wrote nothing but four fuzzy_domain rows.
// A fresh install therefore had no cidr rule, and http://127.0.0.1/ or
// http://2130706433/ (inet_aton form of 127.0.0.1, which curl and browsers
// resolve) sailed through the write gate into the DB. R76 measured exactly that.
// The test drives the shipped seed constant through the real gate so a future
// edit that drops a range fails here instead of silently reopening the hole.
func TestF136BuiltinAssetRulesBlockLoopbackAndMetadata(t *testing.T) {
	if len(builtinAssetInterceptRulesV2) == 0 {
		t.Fatal("内置地址段规则为空：全新部署的回环/云元数据闸门形同虚设")
	}
	block := make([]AssetInterceptRule, 0, len(builtinAssetInterceptRulesV1)+len(builtinAssetInterceptRulesV2))
	for _, s := range append(append([]assetInterceptRuleSeed{}, builtinAssetInterceptRulesV1...), builtinAssetInterceptRulesV2...) {
		block = append(block, AssetInterceptRule{Kind: s.kind, Pattern: s.pattern, Enabled: true, Builtin: true})
	}

	// 1) 必须被拦：回环（含 inet_aton 整数写法）、云元数据、链路本地、未指定、组播。
	mustBlock := []AssetGateInput{
		{Domain: "127.0.0.1"},
		{Domain: "2130706433"}, // == 127.0.0.1
		{Domain: "0x7f.0.0.1"},
		{Domain: "0177.0.0.1"},
		{Domain: "127.1"},
		{IP: "127.0.0.1"},
		{Domain: "localhost"},
		{URL: "http://127.0.0.1:8080/admin"},
		{URL: "http://2130706433/"},
		{Domain: "169.254.169.254"}, // 云元数据（SSRF 经典目标）
		{IP: "169.254.169.254"},
		{Domain: "0.0.0.0"},
		{Domain: "224.0.0.1"},
		{Domain: "::1"},
	}
	for _, in := range mustBlock {
		domains, ips, urls, _ := AssetGateCandidates(in)
		if d := EvaluateAssetGate(block, nil, domains, ips, urls); d.Allowed {
			t.Errorf("内置规则未拦住 %+v: domains=%v ips=%v urls=%v", in, domains, ips, urls)
		}
	}

	// 2) 不得误伤：正常域名/公网 IP 照常放行，且域名规则语义未被改动。
	mustAllow := []AssetGateInput{
		{Domain: "example.com"},
		{Domain: "www.test.cn"},
		{IP: "198.51.100.7"},
		{IP: "203.0.113.9"},
		{URL: "https://example.com/path"},
		{Domain: "dead.beef"},
	}
	for _, in := range mustAllow {
		domains, ips, urls, _ := AssetGateCandidates(in)
		if d := EvaluateAssetGate(block, nil, domains, ips, urls); !d.Allowed {
			t.Errorf("内置规则误拦了正常目标 %+v: %s", in, d.Reason)
		}
	}

	// 3) RFC1918 私网【刻意放行】：内网主机是渗透测试的常见合法目标，
	// notify/http.go 的 SSRF 守卫出于同样理由也放行私网。钉住这个取舍，
	// 免得日后有人"顺手"把私网也加进内置黑名单，把内网测试一起废掉。
	mustNotBlockPrivate := []AssetGateInput{
		{Domain: "10.0.0.1"},
		{Domain: "192.168.1.1"},
		{Domain: "172.16.0.1"},
		{IP: "10.1.2.3"},
	}
	for _, in := range mustNotBlockPrivate {
		domains, ips, urls, _ := AssetGateCandidates(in)
		if d := EvaluateAssetGate(block, nil, domains, ips, urls); !d.Allowed {
			t.Errorf("内置规则拦了 RFC1918 私网 %+v（应为放行）: %s", in, d.Reason)
		}
	}
}

// TestF136AssetRuleSeedIsIdempotent 断言种子写入不会产生重复行 —— 表上没有
// UNIQUE(kind,pattern)，所以 ON CONFLICT 表达不了这件事，靠的是 NOT EXISTS。
// 重复行会让规则列表越滚越长，并让"这条到底是谁加的"无从判断。
func TestF136AssetRuleSeedIsIdempotent(t *testing.T) {
	d, _, _ := testSetup(t)
	// 先注册关闭、后注册删除：t.Cleanup 是后进先出，删除会先跑，那时连接还开着。
	// （反过来写的话删除会打在已关闭的连接上，规则就留在库里了。）
	t.Cleanup(func() { _ = d.Close() })

	// 240.0.0.0/24 是保留段（原 Class E），本仓库测试从不引用它，
	// 所以不会像 198.51.100.0/24 那样与闸门用例互相污染（见 F52）。
	const pattern = "240.0.0.0/24"
	cleanup := func() {
		d.Exec(`DELETE FROM asset_intercept_rules WHERE kind='cidr' AND pattern=$1`, pattern)
	}
	cleanup()
	t.Cleanup(cleanup)

	seed := []assetInterceptRuleSeed{{"cidr", pattern, "f136 idempotency probe"}}
	for i := 0; i < 3; i++ {
		if err := d.insertAssetInterceptRules(seed); err != nil {
			t.Fatalf("第 %d 次写入失败: %v", i+1, err)
		}
	}
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM asset_intercept_rules WHERE kind='cidr' AND pattern=$1`, pattern).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 1 {
		t.Fatalf("重复写入产生了 %d 行（应为 1 行）：种子的 NOT EXISTS 幂等性失效", n)
	}

	// 用户已把该规则关掉时，重复播种不得把它重新启用（种子只负责"补缺失"，不覆盖用户意愿）。
	d.Exec(`UPDATE asset_intercept_rules SET enabled=false WHERE kind='cidr' AND pattern=$1`, pattern)
	if err := d.insertAssetInterceptRules(seed); err != nil {
		t.Fatal(err)
	}
	var enabled bool
	d.QueryRow(`SELECT enabled FROM asset_intercept_rules WHERE kind='cidr' AND pattern=$1`, pattern).Scan(&enabled)
	if enabled {
		t.Fatal("重复播种把用户关掉的规则重新启用了")
	}
}
