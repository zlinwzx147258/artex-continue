package db

import (
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

// F6 归一化加固：尾点(根域名点)形态。
//
// curl / 部分解析器把 "127.0.0.1." 解析成 127.0.0.1，而 glibc inet_aton 与 Go
// net.ParseIP 都拒绝尾点 —— 于是它被当成普通域名放行，cidr/exact_ip 全部落空
// (残留 SSRF)。修复语义：先剥离一个尾点，再走原有 IP 判定；判定失败按域名处理，
// 所以正常 FQDN 绝对名 "example.com." 不会被误判成 IP，也不会被误拒。
func TestNormalizeURIHostIPTrailingDot(t *testing.T) {
	// 尾点写法必须被识别成 IP 并归一到规范 IPv4。
	for _, host := range []string{"127.0.0.1.", "2130706433.", "0x7f.0.0.1.", "0177.0.0.1.", "127.1."} {
		ip, lit, ok := NormalizeURIHostIP(host)
		if !ok || ip == nil {
			t.Fatalf("NormalizeURIHostIP(%q) = %v/%q/%v，尾点写法必须被识别为 IP", host, ip, lit, ok)
		}
		if lit != "127.0.0.1" || ip.String() != "127.0.0.1" {
			t.Fatalf("NormalizeURIHostIP(%q) = %v/%q，期望 127.0.0.1", host, ip, lit)
		}
	}

	// 只剥离一个尾点。"127.0.0.1.." 剥离后剩 "127.0.0.1."，段形不合法 → 判为普通域名
	// （与修复前 "127.0.0.1." 的处理一致），不会变成 IP 候选、也不会被拒。
	// 这是安全性上的不变式：畸形写法绝不能被当成合法 IP 参与 cidr 判定。
	if ip, _, ok := NormalizeURIHostIP("127.0.0.1.."); ok && ip != nil {
		t.Fatalf("双尾点被判成 IP: %v", ip)
	}
	if got := assetDomainIPCandidates("127.0.0.1.."); len(got) != 0 {
		t.Fatalf("双尾点进了 IP 候选: %v", got)
	}

	// 正常 FQDN 绝对名与普通域名：保持按域名处理，绝不能因为剥离尾点被误判成 IP。
	for _, host := range []string{"example.com.", "www.gov.cn.", "localhost.", "example.com", "a.b.c.d.example"} {
		if ip, lit, ok := NormalizeURIHostIP(host); ok {
			t.Fatalf("NormalizeURIHostIP(%q) = %v/%q ok=true，域名不应被当成 IP", host, ip, lit)
		}
	}
}

// F6 归一化加固：v4-compatible IPv6（::7f00:1 / ::127.0.0.1）。
//
// net.ParseIP 认这类字面量，但 to4()==nil、String() 输出 IPv6 → ipnet.Contains 落空；
// 而 Linux 上 V4MAPPED 不覆盖 v4-compatible，connect() 仍会打到 127.0.0.1 → 残留 SSRF。
// 修复语义：前 12 字节全 0 时归一化成对应 IPv4；但排除 ::（未指定）与 ::1（回环，
// IPv6 自身语义），普通 IPv6 与 IPv4-mapped 行为完全不变。
func TestNormalizeURIHostIPv4Compatible(t *testing.T) {
	cases := []struct {
		host string
		want string
	}{
		{"::7f00:1", "127.0.0.1"},
		{"::127.0.0.1", "127.0.0.1"},
		{"0:0:0:0:0:0:7f00:1", "127.0.0.1"},
		{"::a00:1", "10.0.0.1"},
		{"::c0a8:0101", "192.168.1.1"},
		// 行为必须保持不变的形态
		{"::1", "::1"},
		{"::", "::"},
		// "::0.0.0.1" 与 "::127.0.0.1" 是同一个地址 —— Go 的 net.ParseIP 把二者都
		// 规范成 "::1"，to4() 仍为 nil，所以它必须作为 ::1（回环特例）保留 IPv6 语义。
		// 该形态的 SSRF 由 ::1 自身的回环拦截覆盖。
		{"::0.0.0.1", "::1"},
		{"::ffff:127.0.0.1", "127.0.0.1"},
		{"::ffff:10.0.0.1", "10.0.0.1"},
		{"2001:db8::1", "2001:db8::1"},
		{"fe80::1", "fe80::1"},
	}
	for _, c := range cases {
		ip, lit, ok := NormalizeURIHostIP(c.host)
		if !ok || ip == nil {
			t.Fatalf("NormalizeURIHostIP(%q) ok=%v ip=%v，必须识别为 IP", c.host, ok, ip)
		}
		if lit != c.want || ip.String() != c.want {
			t.Fatalf("NormalizeURIHostIP(%q) = %v/%q, want %q", c.host, ip, lit, c.want)
		}
	}
}

// 两个漏网形态必须真正落到 cidr / exact_ip 判定上，而不只是"返回了 IP"。
func TestGateCandidatesTrailingDotAndV4CompatibleHitCIDR(t *testing.T) {
	loopback := []AssetInterceptRule{rule("cidr", "127.0.0.0/8", true)}
	exact := []AssetInterceptRule{rule("exact_ip", "127.0.0.1", true)}
	for _, url := range []string{"http://127.0.0.1./x", "http://2130706433./x", "http://0x7f.0.0.1./x", "http://[::7f00:1]/x", "http://[::127.0.0.1]/x"} {
		domains, ips, urls, _ := AssetGateCandidates(AssetGateInput{URL: url})
		if len(domains) != 0 {
			t.Fatalf("%s: domains=%v，变体 host 不得降级成域名", url, domains)
		}
		if _, _, ok := MatchAssetInterceptRules(loopback, domains, ips, urls); !ok {
			t.Fatalf("%s: CIDR 127.0.0.0/8 未命中, ips=%v", url, ips)
		}
		if _, _, ok := MatchAssetInterceptRules(exact, domains, ips, urls); !ok {
			t.Fatalf("%s: exact_ip 127.0.0.1 未命中, ips=%v", url, ips)
		}
	}

	// 正常的对外域名不受影响：既不被当成 IP，也照常按域名匹配。
	domains, ips, urls, _ := AssetGateCandidates(AssetGateInput{Domain: "ok.example.com", URL: "https://ok.example.com/x"})
	if _, _, ok := MatchAssetInterceptRules(loopback, domains, ips, urls); ok {
		t.Fatalf("正常域名被 CIDR 127.0.0.0/8 命中: domains=%v ips=%v", domains, ips)
	}
	if _, _, ok := MatchAssetInterceptRules([]AssetInterceptRule{rule("fuzzy_domain", ".example.com", true)}, domains, ips, urls); !ok {
		t.Fatalf("正常域名漏配 fuzzy_domain: domains=%v", domains)
	}
}

// 缺陷 4：已落库 legacy 变体 host（domain 列里存 0x7f.0.0.1 这类写法）不复核。
// interceptCandidates 只归一化 URL 的 host，URL 为空而 domain 是变体写法时，
// cidr / exact_ip 规则仍然落空。修复：匹配时对 domain 原文也做一次归一化尝试。
func TestLegacyDomainVariantIPStillHitsGate(t *testing.T) {
	loopback := []AssetInterceptRule{rule("cidr", "127.0.0.0/8", true)}

	for _, legacy := range []string{"127.0.0.1", "0x7f.0.0.1", "127.0.0.1.", "::7f00:1"} {
		a := &Asset{Type: "ip", Domain: legacy}
		domains, ips, urls := a.interceptCandidates()
		if _, _, ok := MatchAssetInterceptRules(loopback, domains, ips, urls); !ok {
			t.Fatalf("legacy domain=%q 未被 CIDR 127.0.0.0/8 命中: domains=%v ips=%v", legacy, domains, ips)
		}
		if _, _, ok := MatchAssetInterceptRules([]AssetInterceptRule{rule("exact_ip", "127.0.0.1", true)}, domains, ips, urls); !ok {
			t.Fatalf("legacy domain=%q 未被 exact_ip 命中: domains=%v ips=%v", legacy, domains, ips)
		}
	}

	// 同一坐标也可能是 legacy ip 列里的变体写法（domain 为空、URL 为空）——
	// ips 路径同样要归一化，否则 exact_ip / cidr 仍会落空。
	for _, legacy := range []string{"0x7f.0.0.1", "127.0.0.1.", "::7f00:1", "2130706433"} { // 单标签整数同样必须命中

		a := &Asset{Type: "ip", IP: legacy}
		domains, ips, urls := a.interceptCandidates()
		if _, _, ok := MatchAssetInterceptRules([]AssetInterceptRule{rule("exact_ip", "127.0.0.1", true)}, domains, ips, urls); !ok {
			t.Fatalf("legacy IP 列 %q 未被 exact_ip 命中: ips=%v", legacy, ips)
		}
		if _, _, ok := MatchAssetInterceptRules(loopback, domains, ips, urls); !ok {
			t.Fatalf("legacy IP 列 %q 未被 CIDR 命中: ips=%v", legacy, ips)
		}
	}

	// 单标签整数的边界（F53/R29 修正）：此前这里断言 domain 路径【不】参与 IP 判定，
	// 理由是「脏数据风险 > 收益，该形态也到不了真实目标」。R29 实测证伪了后半句：
	// Go resolver 拒绝整数 host，但 curl/浏览器按 inet_aton 语义解析，
	// http://2130706433/ 真的连到 127.0.0.1 —— 而 ARTEX 的流量与工具就是 curl 语义。
	// 于是 domain/bound_domains 形态（POST /api/assets、insert_assets 的 root_domain）
	// 能确定性绕过「禁止打回环/内网」这条授权边界，且写入闸门与落库后复核同时失效。
	// 断言因此改为反映正确行为：domain 路径【必须】参与 IP 判定并被拦住。
	if _, _, ok := MatchAssetInterceptRules(loopback, []string{"2130706433"}, nil, nil); !ok {
		t.Fatal(`domain="2130706433" 必须参与 IP 匹配并被 CIDR 127.0.0.0/8 拦住`)
	}
	// 同一坐标也必须经完整闸门入口（AssetGateCandidates）落进 IP 候选，而不只是
	// 匹配函数对裸候选串的表现 —— 这才是 server/assets.go 与 insert_assets 的实际路径。
	gd, gips, _, _ := AssetGateCandidates(AssetGateInput{Domain: "2130706433"})
	if _, _, ok := MatchAssetInterceptRules(loopback, gd, gips, nil); !ok {
		t.Fatalf(`AssetGateCandidates(domain="2130706433") 必须被拦住: domains=%v ips=%v`, gd, gips)
	}
	bd2, bips, _, _ := AssetGateCandidates(AssetGateInput{BoundDomains: []string{"2130706433"}})
	if _, _, ok := MatchAssetInterceptRules(loopback, bd2, bips, nil); !ok {
		t.Fatalf(`AssetGateCandidates(bound_domains=["2130706433"]) 必须被拦住: domains=%v ips=%v`, bd2, bips)
	}
	// exact_ip 与 cidr 两个 kind 都要覆盖，避免只修好 CIDR 一条。
	if _, _, ok := MatchAssetInterceptRules([]AssetInterceptRule{rule("exact_ip", "127.0.0.1", true)}, []string{"2130706433"}, nil, nil); !ok {
		t.Fatal(`domain="2130706433" 必须被 exact_ip 命中`)
	}
	// ips 路径【照常】归一化并拦截（这条是 "http://2130706433/" 的最典型绕过写法；
	// F53 后 domains 与 ips 两条路径语义一致，都不豁免单标签数字）。
	if _, _, ok := MatchAssetInterceptRules(loopback, nil, []string{"2130706433"}, nil); !ok {
		t.Fatal(`ips 里的 "2130706433" 必须继续被拦截`)
	}
	_, cips, _, _ := AssetGateCandidates(AssetGateInput{URL: "http://2130706433/x"})
	if _, _, ok := MatchAssetInterceptRules(loopback, nil, cips, nil); !ok {
		t.Fatalf(`http://2130706433/ 必须仍被拦截, ips=%v`, cips)
	}

	// 畸形写法不得因为这次加固变成 IP 候选（否则等于开一条新的降级通道）。
	for _, malformed := range []string{"256.0.0.1", "1.2.3.4.5", "0x1fffffff00"} {
		if got := assetDomainIPCandidates(malformed); len(got) != 0 {
			t.Fatalf("畸形 domain=%q 进了 IP 候选: %v", malformed, got)
		}
	}

	// 单标签整数参与 domain 路径的 IP 判定（F53 修正，原断言此处为「不参与」）：
	// 语义上与 ips 路径同源 —— inet_aton 下它就是 IP，豁免等于留回环绕过。
	// "1" → 0.0.0.1 落在 0.0.0.0/8 内，必须命中（fail-closed 的必然代价：
	// 名为 "1" 的内网主机名会被这条 IP 规则挡下，见 AssetGateCandidates 注释里的取舍）。
	if _, _, ok := MatchAssetInterceptRules([]AssetInterceptRule{rule("cidr", "0.0.0.0/8", true)}, []string{"1"}, nil, nil); !ok {
		t.Fatal(`domain="1" 应命中 0.0.0.0/8（F53 后 domain 路径参与 IP 判定）`)
	}
	// assetDomainIPCandidates 本身不豁免单标签数字：它是通用归一化（inet_aton
	// 语义下 "2130706433" 就是 127.0.0.1），本次修正只是让 domain 路径也用上它。
	if got := assetDomainIPCandidates("2130706433"); len(got) != 1 || got[0] != "127.0.0.1" {
		t.Fatalf(`assetDomainIPCandidates("2130706433") = %v, want [127.0.0.1]`, got)
	}

	// 【未削弱】正常域名与非 IP 主机名照常按域名处理，绝不能被这次归一化误判成 IP。
	// 这些断言原样保留，另加 "1abc" / "localhost" 等边界形态。
	// 注意 "12.34" / "127.1" 这类「全数字段」不在此列：按 inet_aton 语义它们【本来就是】
	// IP 写法（12.34 → 12.0.0.34），修复前就已经被归一化，不属于本次改动引入的行为。
	for _, name := range []string{"ok.example.com", "www.test.cn", "12345.example.com", "1abc", "localhost"} {
		if got := assetDomainIPCandidates(name); len(got) != 0 {
			t.Fatalf("正常域名/主机名 %q 被归一化成 IP 候选: %v", name, got)
		}
	}
	for _, name := range []string{"ok.example.com", "12345.example.com"} {
		nd, ni, _, _ := AssetGateCandidates(AssetGateInput{Domain: name})
		if _, _, ok := MatchAssetInterceptRules(loopback, nd, ni, nil); ok {
			t.Fatalf("正常域名 %q 被 CIDR 127.0.0.0/8 误命中: domains=%v ips=%v", name, nd, ni)
		}
		if _, _, ok := MatchAssetInterceptRules([]AssetInterceptRule{rule("fuzzy_domain", ".example.com", true)}, nd, ni, nil); !ok {
			t.Fatalf("正常域名 %q 漏配 fuzzy_domain: domains=%v", name, nd)
		}
	}

	// 正常域名资产不受影响：域名原文匹配与 fuzzy_domain 都要照常工作。
	b := &Asset{Type: "root_domain", Domain: "portal.beijing.gov.cn"}
	bd, bi, bu := b.interceptCandidates()
	if _, _, ok := MatchAssetInterceptRules([]AssetInterceptRule{rule("fuzzy_domain", ".gov.cn", true)}, bd, bi, bu); !ok {
		t.Fatalf("正常政府域名资产漏配 fuzzy_domain: domains=%v", bd)
	}
	if _, _, ok := MatchAssetInterceptRules(loopback, bd, bi, bu); ok {
		t.Fatalf("正常域名被 CIDR 命中: domains=%v ips=%v", bd, bi)
	}
	// 域名候选本身必须原样保留（匹配顺序/命中值语义不变）。
	found := false
	for _, d := range bd {
		if d == "portal.beijing.gov.cn" {
			found = true
		}
	}
	if !found {
		t.Fatalf("domain 原文未保留在域名候选中: %v", bd)
	}
}

// 缺陷 2：RegisterTaskAssetScopes 不过闸门 —— scope 本身就是引擎的合法目标来源，
// 且会真的 UpsertRootDomain/UpsertIP 写进跨任务共享资产库。
// 本测试用【内置 .gov.cn 黑名单】验证，不依赖测试自建的规则，证明真实拦得住。
func TestRegisterTaskAssetScopesEnforcesAssetGate(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() }) // LIFO: 行清理注册在后面，需要活着的连接

	task, err := d.CreateTask("f6 scope gate", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })

	stamp := time.Now().UnixNano()
	govHost := fmt.Sprintf("www.f6gate-%d.gov.cn", stamp)
	okHost := fmt.Sprintf("f6ok-%d.example.com", stamp)
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM assets WHERE domain LIKE $1 OR url LIKE $1`, "%f6gate-"+fmt.Sprint(stamp)+"%")
		_, _ = d.Exec(`DELETE FROM assets WHERE domain LIKE $1`, "%f6ok-"+fmt.Sprint(stamp)+"%")
	})

	assetsWith := func(fragment string) int {
		t.Helper()
		var n int
		if err := d.QueryRow(`SELECT count(*) FROM assets WHERE domain LIKE $1 OR url LIKE $1`, "%"+fragment+"%").Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	scopesFor := func() int {
		t.Helper()
		var n int
		if err := d.QueryRow(`SELECT count(*) FROM task_scope WHERE task_id=$1`, task.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}

	// 1. scope 写政府域名 → 拒绝，且资产与 task_scope 都不落库。
	_, err = d.Assets().RegisterTaskAssetScopes(task.ID, []ScopeInput{{Kind: "domain", Value: govHost}})
	if !errors.Is(err, ErrTaskAssetInvalid) {
		t.Fatalf("scope 含 .gov.cn 应被拒绝, err=%v", err)
	}
	if !strings.Contains(err.Error(), "资产拦截规则") {
		t.Fatalf("拒绝原因应指出资产拦截规则, err=%v", err)
	}
	if n := assetsWith("f6gate-" + fmt.Sprint(stamp)); n != 0 {
		t.Fatalf("被拒的政府域名仍落库 (%d 行)", n)
	}
	if n := scopesFor(); n != 0 {
		t.Fatalf("被拒的政府域名仍写入 task_scope (%d 行)", n)
	}

	// 2. 整批判定：正常域名 + 政府域名混在一批 → 整批拒绝，正常域名也不能落库。
	_, err = d.Assets().RegisterTaskAssetScopes(task.ID, []ScopeInput{
		{Kind: "domain", Value: okHost},
		{Kind: "domain", Value: govHost},
	})
	if !errors.Is(err, ErrTaskAssetInvalid) {
		t.Fatalf("混批含 .gov.cn 应整批拒绝, err=%v", err)
	}
	if n := assetsWith("f6ok-" + fmt.Sprint(stamp)); n != 0 {
		t.Fatalf("整批拒绝时正常域名仍落库 (%d 行)", n)
	}
	if n := scopesFor(); n != 0 {
		t.Fatalf("整批拒绝时仍写入 task_scope (%d 行)", n)
	}

	// 3. 回归保护：正常域名照常可用（资产 + task_scope 都写入）。
	mutation, err := d.Assets().RegisterTaskAssetScopes(task.ID, []ScopeInput{{Kind: "domain", Value: okHost}})
	if err != nil {
		t.Fatalf("正常域名应照常注册, err=%v", err)
	}
	if mutation.ScopesAdded != 1 || mutation.AssetsLinked != 1 {
		t.Fatalf("正常域名 mutation 异常: %+v", mutation)
	}
	if n := assetsWith("f6ok-" + fmt.Sprint(stamp)); n == 0 {
		t.Fatal("正常域名未落库")
	}
	if n := scopesFor(); n != 1 {
		t.Fatalf("正常域名 task_scope 行数 = %d, want 1", n)
	}

	// 4. IP/CIDR 形态同样过闸门（用一条仅本测试可见的全局 cidr 拦截规则验证）。
	// F52: 拦截段改用 100.65.0.0/16（全仓唯一引用本测试），放行段保留 198.51.100.0/24。
	// 原先是「拦截 198.18.0.0/15 + 放行 198.51.100.0/24」——两者互不包含，逻辑上
	// 本就正确；但同文件的 296 行会把 198.51.100.0/24 写成 task scope，而 server/
	// asset_gate_test.go 曾把 198.51.100.0/24 写成全局拦截规则。一旦那条规则残留，
	// 本处「未被拦截的 CIDR 照常可用」就会被拦下。换到零引用的 100.65.0.0/16 后，
	// 两侧都与任何跨包规则无交集。
	// 注意：拦截段必须【真包含】被测值 —— /16 ⊃ /24（沿用原来 /15 ⊃ /24 的形状）。
	// 写成 100.65.0.0/24 ⊃ 100.65.7.0/24 是不成立的（第三段 0 ≠ 7），那种写法会让
	// 断言静默变成"没命中"，而不是编译期报错。
	blocked, err := d.CreateAssetInterceptRule("cidr", "100.65.0.0/16", "f6 scope gate test", true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteAssetInterceptRule(blocked.ID) })
	if _, err := d.Assets().RegisterTaskAssetScopes(task.ID, []ScopeInput{{Kind: "cidr", Value: "100.65.7.0/24"}}); !errors.Is(err, ErrTaskAssetInvalid) {
		t.Fatalf("越界/被拦截 CIDR 应被拒绝, err=%v", err)
	}
	// 未被拦截的 CIDR 照常可用。
	if _, err := d.Assets().RegisterTaskAssetScopes(task.ID, []ScopeInput{{Kind: "cidr", Value: "198.51.100.0/24"}}); err != nil {
		t.Fatalf("未被拦截的 CIDR 应照常可用, err=%v", err)
	}
	if err := d.QueryRow(`SELECT count(*) FROM assets WHERE ip=$1 AND type='ip'`, "198.51.100.0/24").Scan(new(int)); err != nil {
		t.Fatal(err)
	}
}
