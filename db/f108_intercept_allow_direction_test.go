package db

import (
	"testing"
)

// F108 · 缺口 J 的补测：钉住白名单(allow)方向的【方向敏感】语义。
//
// F103 的变异测试发现：把 allow 分支放宽成"有交集即放行"（`|| true`）后，
// **全仓没有任何测试失败** —— 因为 grep 全仓 `_test.go` 对
// `interceptMatchMode` / `MatchAssetInterceptRulesMode` 零引用。
// F68 新增的这条安全语义（作者写在注释里的"白名单只放行完全被包含的网段"）
// 此前完全没有被钉住。
//
// 本文件补的就是这层：
//   - 直接调用 MatchAssetInterceptRulesMode(..., interceptMatchAllow) —— 断言命中/不命中；
//   - 再走 EvaluateAssetGate（生产路径）断言放行/拒绝；
//   - 并与 block 方向【交叉对照】：同一对网段在两个方向上的结论必须相反，
//     这才是"方向敏感"的真正含义，也是唯一能把 allow/block 用一个 mode 值
//     区分开的断言形态。
//
// 红/绿实证（F108 已跑）：把 allow 分支的 `cidrNetContains(ipnet, cnet)`
// 换成 `cidrNetIntersects(ipnet, cnet)`（即 F103 变异 J 的形态）后，
// 本文件的 TestF108AllowDirectionIsNotIntersection 与
// TestF108AllowBlockDirectionsDisagreeByDesign 立刻 FAIL。

// allowRules 是白名单方向的规则集（cidr 规则 + 启用）。
func allowRules() []AssetInterceptRule {
	return []AssetInterceptRule{rule("cidr", "10.0.0.0/8", true)}
}

// TestF108AllowDirectionIsNotIntersection 直接钉住 MatchAssetInterceptRulesMode 的
// allow 方向：只有【完全被包含】才算命中。
//
// 若把 allow 放宽成"有交集即命中"，下面 "10.0.0.0/7" / "0.0.0.0/0" / "10.0.0.0/7"
// 三个越界网段会全部变成命中 → 本测试 FAIL。
func TestF108AllowDirectionIsNotIntersection(t *testing.T) {
	rules := allowRules()

	// ① 完全落在白名单内 → 必须命中（放行的正当情形，不能被误伤）。
	for _, cand := range []string{
		"10.0.0.0/8",      // 相等
		"10.1.2.0/24",     // 真子集
		"10.255.255.0/24", // 边界上的真子集
		"10.0.0.0/9",      // 半区
		"10.0.0.1/32",     // 单地址
		"10.0.0.0/32",     // 网络地址本身
		"10.255.255.255/32",
	} {
		if _, v, ok := MatchAssetInterceptRulesMode(rules, nil, []string{cand}, nil, interceptMatchAllow); !ok {
			t.Errorf("allow: 网段 %q 完全落在白名单 10.0.0.0/8 内，必须命中（v=%q）", cand, v)
		}
	}

	// ② 越界（比白名单更宽 / 只部分重叠 / 完全不相交）→ 必须【不】命中。
	for _, cand := range []string{
		"10.0.0.0/7",   // 覆盖 11.0.0.0/8 —— F103 注释里点名的那个洞
		"0.0.0.0/0",    // 全网
		"0.0.0.0/1",    // 覆盖 10/8 之外的 0-127
		"8.0.0.0/5",    // 覆盖 8.0.0.0-15.255.255.255
		"11.0.0.0/8",   // 完全不相交
		"9.0.0.0/8",    // 完全不相交（相邻）
		"192.0.2.0/24", // TEST-NET-1
		"::/0",         // 地址族不同
	} {
		if _, v, ok := MatchAssetInterceptRulesMode(rules, nil, []string{cand}, nil, interceptMatchAllow); ok {
			t.Errorf("allow: 网段 %q 并未完全落在白名单 10.0.0.0/8 内，不得命中（命中值 %q）—— 白名单越界授权", cand, v)
		}
	}
}

// TestF108BlockDirectionStaysIntersection 是 allow 方向的【对照】：
// block 方向必须保持"有交集即命中"（fail-closed 拒绝），否则洞的方向会反过来 ——
// 被禁网段可以靠登记一个包含它的更大网段整体绕开。
func TestF108BlockDirectionStaysIntersection(t *testing.T) {
	rules := []AssetInterceptRule{rule("cidr", "100.65.7.128/25", true)}

	for _, cand := range []string{
		"100.65.7.0/24",   // 覆盖被禁段
		"100.65.0.0/16",   // 粗粒度父网段
		"100.65.7.128/25", // 相等
		"100.65.7.200/32", // 真子集
		"100.65.7.128/26", // 真子集
	} {
		if _, _, ok := MatchAssetInterceptRulesMode(rules, nil, []string{cand}, nil, interceptMatchBlock); !ok {
			t.Errorf("block: 网段 %q 与拦截段有交集，必须命中（拒绝）", cand)
		}
	}
	for _, cand := range []string{
		"100.65.7.0/25",   // 相邻不相交
		"100.65.0.0/24",   // 第三段不同
		"198.51.100.0/24", // TEST-NET-2
	} {
		if _, _, ok := MatchAssetInterceptRulesMode(rules, nil, []string{cand}, nil, interceptMatchBlock); ok {
			t.Errorf("block: 网段 %q 与拦截段无交集，不得命中（否则正常目标被误拦）", cand)
		}
	}
}

// TestF108AllowBlockDirectionsDisagreeByDesign 是"方向敏感"的核心断言：
// 同一对网段在 block 与 allow 两个方向上的结论【必须相反】。
//
// 这正是 F103 变异 J 无法被现有测试发现的原因：只有一个方向被断言时，
// 把两个 mode 换成同一个判定函数不会有任何测试失败。
// 用 /16 vs /24 这一对（互为包含关系但不等）做交叉矩阵：
//   - block 规则 /16、候选 /24 → 交集 → 命中（拒绝）
//   - allow 规则 /16、候选 /24 → 完全包含 → 命中（放行）
//   - block 规则 /24、候选 /16 → 交集 → 命中（拒绝）
//   - allow 规则 /24、候选 /16 → 越界 → 不命中（拒绝）
//
// 第 4 行是唯一在"两个 mode 相同"时会翻转的格；前三行必须独立成立，
// 否则说明我把方向搞反了。
func TestF108AllowBlockDirectionsDisagreeByDesign(t *testing.T) {
	cases := []struct {
		name       string
		ruleCIDR   string
		cand       string
		wantBlock  bool
		wantAllow  bool
		wantReason string
	}{
		{"规则/16 候选/24（候选落在规则内）", "10.0.0.0/16", "10.0.5.0/24", true, true, "两个方向都应命中：候选完全落在规则网段内"},
		{"规则/24 候选/16（候选比规则更宽）", "10.0.0.0/24", "10.0.0.0/16", true, false, "方向敏感的分水岭：block 命中（有交集），allow 不命中（越界）"},
		{"规则/24 候选/24 相等", "10.0.0.0/24", "10.0.0.0/24", true, true, "相等既是交集也是包含"},
		{"规则/25 候选/24 部分覆盖", "10.0.0.128/25", "10.0.0.0/24", true, false, "block 命中（覆盖被禁段），allow 不命中（越界）"},
		{"规则/24 候选/25 真子集", "10.0.0.0/24", "10.0.0.128/25", true, true, "真子集同时满足交集与包含"},
		{"完全不相交", "10.0.0.0/24", "192.0.2.0/24", false, false, "两个方向都不命中"},
		{"地址族不同", "10.0.0.0/8", "::/0", false, false, "IPv4 与 IPv6 永不相交"},
	}
	for _, c := range cases {
		blockRules := []AssetInterceptRule{rule("cidr", c.ruleCIDR, true)}
		_, _, gotBlock := MatchAssetInterceptRulesMode(blockRules, nil, []string{c.cand}, nil, interceptMatchBlock)
		if gotBlock != c.wantBlock {
			t.Errorf("%s: block(规则 %s, 候选 %s) = %v, want %v",
				c.name, c.ruleCIDR, c.cand, gotBlock, c.wantBlock)
		}
		alwRules := []AssetInterceptRule{rule("cidr", c.ruleCIDR, true)}
		_, _, gotAllow := MatchAssetInterceptRulesMode(alwRules, nil, []string{c.cand}, nil, interceptMatchAllow)
		if gotAllow != c.wantAllow {
			t.Errorf("%s: allow(规则 %s, 候选 %s) = %v, want %v —— %s",
				c.name, c.ruleCIDR, c.cand, gotAllow, c.wantAllow, c.wantReason)
		}
	}

	// 至少有若干格必须"两个方向结论不同"，否则本测试不能证明方向被区分开。
	// 这是一个元断言：防止将来有人把表改成全是同值（那样测试会变成恒真）。
	differ := 0
	for _, c := range cases {
		if c.wantBlock != c.wantAllow {
			differ++
		}
	}
	if differ == 0 {
		t.Fatal("用例表里没有任何一格的 block/allow 结论不同 —— 本测试失去了钉住方向语义的能力")
	}
}

// TestF108AllowGateRejectsSupersetEndToEnd 走生产入口 EvaluateAssetGate
// （agent/tools_insert.go 与 db/asset_gate.go 用的就是它），确认
// "有交集即放行"这个洞在端到端路径上确实被堵住。
func TestF108AllowGateRejectsSupersetEndToEnd(t *testing.T) {
	allow := allowRules()

	// ① 越界的更大网段必须被拒绝 —— 这是 F68 修的那个授权越界。
	for _, cand := range []string{"10.0.0.0/7", "0.0.0.0/0", "8.0.0.0/5"} {
		d := EvaluateAssetGate(nil, allow, nil, []string{cand}, nil)
		if d.Allowed {
			t.Errorf("白名单 10.0.0.0/8 下，越界网段 %q 被放行（reason=%q）—— 越界部分被一并授权", cand, d.Reason)
		}
		if d.Reason == "" {
			t.Errorf("拒绝 %q 时必须给出原因，实得空字符串", cand)
		}
	}

	// ② 白名单内的网段必须放行（不能把修复变成误杀）。
	for _, cand := range []string{"10.1.2.0/24", "10.0.0.0/8", "10.0.0.0/9"} {
		if d := EvaluateAssetGate(nil, allow, nil, []string{cand}, nil); !d.Allowed {
			t.Errorf("白名单内的网段 %q 被拒绝（reason=%q）", cand, d.Reason)
		}
	}

	// ③ 单个 IP（非网段候选）的旧语义不变：落在白名单内放行，否则拒绝。
	for _, ip := range []string{"10.1.2.3", "10.255.255.255"} {
		if d := EvaluateAssetGate(nil, allow, nil, []string{ip}, nil); !d.Allowed {
			t.Errorf("白名单内的 IP %s 被拒绝（reason=%q）", ip, d.Reason)
		}
	}
	for _, ip := range []string{"11.0.0.1", "192.0.2.5"} {
		if d := EvaluateAssetGate(nil, allow, nil, []string{ip}, nil); d.Allowed {
			t.Errorf("白名单外的 IP %s 被放行", ip)
		}
	}
}

// TestF108AllowDirectionIgnoresDisabledRules 钉住一个容易在重构中丢掉的细节：
// 未启用的 allow 规则不算命中（MatchAssetInterceptRulesMode 的 `if !r.Enabled` 短路），
// 因此 /7 不会因为存在一条 disabled 的更粗规则而被放行。
func TestF108AllowDirectionIgnoresDisabledRules(t *testing.T) {
	rules := []AssetInterceptRule{
		rule("cidr", "10.0.0.0/7", false), // disabled：绝不能授权
		rule("cidr", "10.0.0.0/8", true),
	}
	if _, _, ok := MatchAssetInterceptRulesMode(rules, nil, []string{"10.0.0.0/7"}, nil, interceptMatchAllow); ok {
		t.Error("候选 10.0.0.0/7 只被【未启用】的 /7 规则包含，不得判定为命中白名单")
	}
	// 启用的 /8 仍然正常放行其内部网段。
	if _, _, ok := MatchAssetInterceptRulesMode(rules, nil, []string{"10.0.0.0/9"}, nil, interceptMatchAllow); !ok {
		t.Error("候选 10.0.0.0/9 落在启用的 /8 内，应命中")
	}
	// allowRules 里全是 disabled 时，闸门按"未启用白名单"处理 → 全部放行。
	onlyDisabled := []AssetInterceptRule{rule("cidr", "10.0.0.0/8", false)}
	if d := EvaluateAssetGate(nil, onlyDisabled, nil, []string{"0.0.0.0/0"}, nil); !d.Allowed {
		t.Errorf("白名单规则全部未启用时不应生效，实得拒绝（reason=%q）", d.Reason)
	}
}

// TestF108AllowDirectionNonCIDRCandidates 覆盖 allow 方向下的非网段候选：
// exact_ip / fuzzy_domain 等分支不经过 mode 判定，两个方向结果必须一致 ——
// 若 mode 被错误地套到这些分支上，本测试会 FAIL。
func TestF108AllowDirectionNonCIDRCandidates(t *testing.T) {
	exact := []AssetInterceptRule{rule("exact_ip", "10.1.2.3", true)}
	for _, mode := range []interceptMatchMode{interceptMatchBlock, interceptMatchAllow} {
		if _, _, ok := MatchAssetInterceptRulesMode(exact, nil, []string{"10.1.2.3"}, nil, mode); !ok {
			t.Errorf("mode=%d: exact_ip 命中判定被 mode 影响（应无关）", mode)
		}
		if _, _, ok := MatchAssetInterceptRulesMode(exact, nil, []string{"10.1.2.4"}, nil, mode); ok {
			t.Errorf("mode=%d: exact_ip 对不相等 IP 误命中", mode)
		}
	}
	fuzzy := []AssetInterceptRule{rule("fuzzy_domain", ".internal.example", true)}
	for _, mode := range []interceptMatchMode{interceptMatchBlock, interceptMatchAllow} {
		if _, _, ok := MatchAssetInterceptRulesMode(fuzzy, []string{"a.internal.example"}, nil, nil, mode); !ok {
			t.Errorf("mode=%d: fuzzy_domain 命中判定被 mode 影响（应无关）", mode)
		}
	}
}

// TestF108AllowDirectionTable 把一批网段关系做成表驱动矩阵，
// 覆盖 TestF68CIDRAllowGateRequiresContainment 未枚举的边界（IPv6、
// 非字节对齐掩码、相邻网段），使"有交集即放行"这一放宽在任一行都会被抓到。
func TestF108AllowDirectionTable(t *testing.T) {
	cases := []struct {
		rule, cand string
		want       bool
	}{
		// IPv4 非字节对齐掩码
		// 算术核对：10.0.0.0/12 = 10.0.0.0–10.15.255.255。
		{"10.0.0.0/12", "10.8.0.0/13", true},  // 10.8–10.15，完整落在 /12 内
		{"10.0.0.0/13", "10.0.0.0/12", false}, // 候选更宽 → 越界
		{"10.0.0.0/12", "10.0.0.0/12", true},  // 相等
		{"10.0.0.0/12", "10.0.0.0/10", false}, // 10.0–10.63，跨出 /12 上界 → 相交但不被包含
		{"10.0.0.0/31", "10.0.0.0/32", true},
		{"10.0.0.0/32", "10.0.0.0/31", false},
		{"10.0.0.0/30", "10.0.0.2/32", true},
		{"10.0.0.2/32", "10.0.0.0/30", false},
		// 相邻
		{"10.0.0.0/25", "10.0.0.128/25", false},
		{"10.0.0.0/25", "10.0.0.0/25", true},
		// 混合：规则比候选窄，但候选的网络地址落在规则内（F68 点名的陷阱形态）
		{"10.0.0.0/8", "10.0.0.0/7", false},
		{"100.65.7.128/25", "100.65.7.0/24", false},
		// IPv6
		{"2001:db8::/32", "2001:db8:1::/48", true},
		{"2001:db8::/32", "2001:db8::/31", false},
		{"2001:db8::/32", "2001:db9::/48", false},
		{"::/0", "10.0.0.0/8", false}, // 地址族不同
		{"10.0.0.0/8", "::/0", false},
	}
	for _, c := range cases {
		rules := []AssetInterceptRule{rule("cidr", c.rule, true)}
		if _, _, got := MatchAssetInterceptRulesMode(rules, nil, []string{c.cand}, nil, interceptMatchAllow); got != c.want {
			t.Errorf("allow(规则 %s, 候选 %s) = %v, want %v", c.rule, c.cand, got, c.want)
		}
		// 通过闸门入口再确认一次（拒绝理由必须非空）。
		d := EvaluateAssetGate(nil, rules, nil, []string{c.cand}, nil)
		if d.Allowed != c.want {
			t.Errorf("gate(规则 %s, 候选 %s): allowed=%v, want %v (reason=%q)", c.rule, c.cand, d.Allowed, c.want, d.Reason)
		}
		if !d.Allowed && d.Reason == "" {
			t.Errorf("gate(规则 %s, 候选 %s): 拒绝时理由为空", c.rule, c.cand)
		}
	}
}

// TestF108AllowDirectionBatchAnyBadItemRejects 钉住【批量】语义：
// EvaluateAssetGateInputs 任意一项越界 → 整批拒绝（RegisterTaskAssetScopes 与
// POST /api/assets 都是"任一条被拒 → 整批不写"）。
func TestF108AllowDirectionBatchAnyBadItemRejects(t *testing.T) {
	allow := allowRules()

	// ① 多【项】批量：越界项无论排在第几，整批都必须被拒，且下标指向那一项。
	//    这里刻意用 IP 与 CIDR 都明确越界的项（11.0.0.0 / 11.0.0.0/8、
	//    192.0.2.0 / 192.0.2.0/24），使断言不受 F108 另发现的
	//    「CIDR 超集靠 IP 部分蒙混」缺口影响（见 TestF108KnownHole…）。
	bad := []AssetGateInput{
		{IP: "11.0.0.0", ServiceIP: "11.0.0.0/8"},
		{IP: "192.0.2.0", ServiceIP: "192.0.2.0/24"},
	}
	for i, b := range bad {
		items := []AssetGateInput{
			{IP: "10.1.2.0", ServiceIP: "10.1.2.0/24"}, // 合法项
			b, // 越界项
		}
		d, idx := EvaluateAssetGateInputs(nil, allow, items)
		if d.Allowed {
			t.Errorf("case %d: 批量含越界项 %+v，整批必须被拒", i, b)
		}
		if idx != 1 {
			t.Errorf("case %d: 被拒下标 = %d, want 1", i, idx)
		}
		if d.Reason == "" {
			t.Errorf("case %d: 拒绝理由为空", i)
		}
		// 反向顺序：越界项在前，下标必须是 0。
		d2, idx2 := EvaluateAssetGateInputs(nil, allow, []AssetGateInput{b, {IP: "10.1.2.0", ServiceIP: "10.1.2.0/24"}})
		if d2.Allowed || idx2 != 0 {
			t.Errorf("case %d(越界项在前): allowed=%v idx=%d, want false/0", i, d2.Allowed, idx2)
		}
	}

	// ② 全合法批量必须放行（修复不能被做成误杀）。
	d, idx := EvaluateAssetGateInputs(nil, allow, []AssetGateInput{
		{IP: "10.1.2.0", ServiceIP: "10.1.2.0/24"},
		{IP: "10.2.0.0", ServiceIP: "10.2.0.0/16"},
	})
	if !d.Allowed || idx != -1 {
		t.Errorf("全合法批量被拒：allowed=%v idx=%d reason=%q", d.Allowed, idx, d.Reason)
	}
}

// TestF108CIDRScopeSupersetRejectedByItsIPPart 是 F108 在补测缺口 J 时【新发现】的
// fail-open（F112 已修）的回归测试。它不是 F103 变异 J 的形态（allow 方向对
// 【网段候选】的判定本身一直是严的，见上面的用例），而是 scope 登记路径上的一条旁路。
//
// 机制（修复前）：AssetGateCandidates（scopeGateInputFor 的产物）对 kind=cidr 会同时放入
//
//	IP      = CIDR 里的【地址】      （如 10.0.0.0/20 → "10.0.0.0"）
//	ServiceIP = CIDR 原文            （如 "10.0.0.0/20"）
//
// 而 allow 方向与 block 方向共用【任一候选命中即该项放行】的循环。于是白名单
// allow 10.0.0.0/8 时，登记 scope 10.0.0.0/7（覆盖 10.0.0.0–11.255.255.255，越界）：
//   - 候选 "10.0.0.0/7" 走网段关系 → cidrNetContains(/8, /7)=false → 不命中（正确）
//   - 候选 "10.0.0.0"   走 ipnet.Contains → 在 /8 内 → 命中 → 【整项放行】
//
// 修复（F112，见 asset_intercept_match.go 的 cidrCandidateExceedsAllow）：白名单方向
// 增加前置守卫 —— 只要本项带着网段候选，该网段候选就必须被白名单【完全包含】。
// 收紧点选在 allow 判定而不是删掉 IP 候选，因为那个候选本身是对的：它是 exact_ip
// 规则的正当入口，也是 block 方向判定 CIDR 规则的一部分；错的只是「更宽的网段拆出
// 地址后，让那个地址代表整个网段获准」。
//
// 本测试现已【断言拒绝】。修复前它在真 PG 上返回 err=<nil>/ScopesAdded:1 并落库。
func TestF108CIDRScopeSupersetRejectedByItsIPPart(t *testing.T) {
	allow := allowRules() // 白名单 10.0.0.0/8

	// 前提：纯网段候选的判定是严的（与修复无关，防止本测试退化成恒真）。
	if _, _, ok := MatchAssetInterceptRulesMode(allow, nil, []string{"10.0.0.0/7"}, nil, interceptMatchAllow); ok {
		t.Fatal("前提失效：纯 CIDR 候选 10.0.0.0/7 竟然命中白名单 10.0.0.0/8")
	}
	// 越界网段即便同时带着「落在白名单内的地址候选」，整项也必须被拒。
	d, _ := EvaluateAssetGateInputs(nil, allow, []AssetGateInput{
		{IP: "10.0.0.0", ServiceIP: "10.0.0.0/7"},
	})
	if d.Allowed {
		t.Fatalf("越界 CIDR scope {IP:10.0.0.0 ServiceIP:10.0.0.0/7} 被整项放行 —— " +
			"白名单 10.0.0.0/8 之外的 11.0.0.0/8 被一并授权（fail-open 复发）")
	}
	if d.Reason == "" {
		t.Error("拒绝时必须给出原因，实得空字符串")
	}

	// 同形态的多个越界幅度都必须被拒（不只 /7 这一格）。
	for _, in := range []AssetGateInput{
		{IP: "10.0.0.0", ServiceIP: "10.0.0.0/7"},    // 覆盖 11/8
		{IP: "10.0.0.0", ServiceIP: "0.0.0.0/0"},     // 全网
		{IP: "10.0.0.0", ServiceIP: "10.0.0.0/4"},    // 更宽
		{IP: "10.0.0.0", ServiceIP: "8.0.0.0/5"},     // 覆盖 8-15
		{IP: "10.0.0.0", ServiceIP: "11.0.0.0/8"},    // 完全不相交，地址候选也不在白名单内
		{IP: "192.0.2.0", ServiceIP: "192.0.2.0/24"}, // 不相交
	} {
		if d, _ := EvaluateAssetGateInputs(nil, allow, []AssetGateInput{in}); d.Allowed {
			t.Errorf("%+v 越出白名单 10.0.0.0/8，必须拒绝（reason=%q）", in, d.Reason)
		}
	}

	// 反向：被白名单【完全包含】的网段仍必须放行（修复不得变成误杀）。
	for _, in := range []AssetGateInput{
		{IP: "10.0.0.0", ServiceIP: "10.0.0.0/8"},  // 相等
		{IP: "10.0.0.0", ServiceIP: "10.0.0.0/9"},  // 真子集
		{IP: "10.1.2.0", ServiceIP: "10.1.2.0/24"}, // 真子集
		{IP: "10.255.255.0", ServiceIP: "10.255.255.0/24"},
	} {
		if d, _ := EvaluateAssetGateInputs(nil, allow, []AssetGateInput{in}); !d.Allowed {
			t.Errorf("%+v 完全落在白名单 10.0.0.0/8 内，必须放行（reason=%q）", in, d.Reason)
		}
	}

	// 纯 IP 项（无网段候选）语义不变：精确 IP 白名单必须照常放行。
	exactAllow := []AssetInterceptRule{rule("exact_ip", "10.1.2.3", true)}
	for _, in := range []AssetGateInput{
		{IP: "10.1.2.3"}, // 纯 IP，命中精确 IP 白名单
		{IP: "10.1.2.3", ServiceIP: ""},
	} {
		if d, _ := EvaluateAssetGateInputs(nil, exactAllow, []AssetGateInput{in}); !d.Allowed {
			t.Errorf("纯 IP 项 %+v 命中 exact_ip 白名单，必须放行（reason=%q）—— 修复误伤了精确 IP 规则", in, d.Reason)
		}
	}
}

// TestF112ScopeGateInputForCIDRAllowComposition 走【真实生产映射】而不只是手写的
// {IP, ServiceIP} 字面量：ParseScopeInput → scopeGateInputFor → EvaluateAssetGateInputs。
//
// 为什么必须补这一层：F112 的洞不在单个函数里，而在两者的**组合**上 ——
// scopeGateInputFor 对 kind=cidr 同时产出「网段候选」与「地址候选」，而 allow 判定
// 当时是「任一候选命中即放行」。手写输入对的用例无法证明这条组合真的被堵住
// （比如有人日后改回 scopeGateInputFor 只放网段候选、或又给 allow 换回交集语义）。
// 本测试是纯函数，不依赖 PG，因此不会因数据库不可用而静默 SKIP。
func TestF112ScopeGateInputForCIDRAllowComposition(t *testing.T) {
	gateFor := func(kind, value string) AssetGateInput {
		t.Helper()
		p, err := ParseScopeInput(ScopeInput{Kind: kind, Value: value})
		if err != nil {
			t.Fatalf("ParseScopeInput(%s,%s): %v", kind, value, err)
		}
		return scopeGateInputFor(p)
	}

	// ① 组合的形态前提：kind=cidr 的项确实同时带着地址候选与网段候选（洞的物质基础）。
	//    主机位在 ParseScopeLine 里已被归零，故 10.0.5.7/20 → IP=10.0.0.0。
	cidrIn := gateFor("cidr", "10.0.5.7/20")
	if cidrIn.IP != "10.0.0.0" || cidrIn.ServiceIP != "10.0.0.0/20" {
		t.Fatalf("kind=cidr 的闸门输入形态变了：%+v（本测试前提是 IP=网络地址、ServiceIP=CIDR 原文）", cidrIn)
	}

	// ② 白名单 10.0.0.0/24：越界网段（其网络地址恰好落在白名单内）必须被拒。
	//    修复前 10.0.0.0/20 会因地址候选 10.0.0.0 命中而整项放行。
	allow24 := []AssetInterceptRule{rule("cidr", "10.0.0.0/24", true)}
	for _, v := range []string{"10.0.0.0/20", "10.0.0.0/16", "10.0.0.0/23", "10.0.1.0/24", "10.0.5.0/24"} {
		if d, _ := EvaluateAssetGateInputs(nil, allow24, []AssetGateInput{gateFor("cidr", v)}); d.Allowed {
			t.Errorf("白名单 10.0.0.0/24 下登记 cidr %s 被放行（reason=%q）—— 越界范围被授权（fail-open）", v, d.Reason)
		}
	}
	// 反向：/24 及其子网仍必须放行（不能变成误杀）。
	for _, v := range []string{"10.0.0.0/24", "10.0.0.0/25", "10.0.0.128/25", "10.0.0.5/32"} {
		if d, _ := EvaluateAssetGateInputs(nil, allow24, []AssetGateInput{gateFor("cidr", v)}); !d.Allowed {
			t.Errorf("白名单 10.0.0.0/24 内的 cidr %s 被拒（reason=%q）", v, d.Reason)
		}
	}

	// ③ 白名单 10.0.0.0/17：其子网 /24 必须放行；其【超集】 /16 必须被拒。
	//    这里刻意用 /17 而不是 /16 作白名单：ParseScopeInput 对 IPv4 的分段下限是 /16
	//    （更宽的网段直接报「网段过宽」），所以只有 /17 及更细的白名单才有合法的
	//    「超集候选」可用来测越界方向。
	allow17 := []AssetInterceptRule{rule("cidr", "10.0.0.0/17", true)}
	if d, _ := EvaluateAssetGateInputs(nil, allow17, []AssetGateInput{gateFor("cidr", "10.0.0.0/24")}); !d.Allowed {
		t.Errorf("白名单 10.0.0.0/17 内的 cidr 10.0.0.0/24 被误拒（reason=%q）", d.Reason)
	}
	if d, _ := EvaluateAssetGateInputs(nil, allow17, []AssetGateInput{gateFor("cidr", "10.0.0.0/16")}); d.Allowed {
		t.Error("白名单 10.0.0.0/17 下登记其超集 cidr 10.0.0.0/16（越界到 10.0.128.0/17）被放行")
	}
	// 白名单 10.0.0.0/16 内的合法子网也照常放行。
	allow16 := []AssetInterceptRule{rule("cidr", "10.0.0.0/16", true)}
	if d, _ := EvaluateAssetGateInputs(nil, allow16, []AssetGateInput{gateFor("cidr", "10.0.0.0/24")}); !d.Allowed {
		t.Errorf("白名单 10.0.0.0/16 内的 cidr 10.0.0.0/24 被误拒（reason=%q）", d.Reason)
	}
	if d, _ := EvaluateAssetGateInputs(nil, allow16, []AssetGateInput{gateFor("cidr", "10.1.0.0/16")}); d.Allowed {
		t.Error("白名单 10.0.0.0/16 外的 cidr 10.1.0.0/16 被放行")
	}

	// ④ kind=ip 的项（/32，无网段候选）语义不变：落在 cidr 白名单内的 IP 仍放行。
	if d, _ := EvaluateAssetGateInputs(nil, allow24, []AssetGateInput{gateFor("ip", "10.0.0.5")}); !d.Allowed {
		t.Errorf("白名单 10.0.0.0/24 内的 ip 10.0.0.5 被误拒（reason=%q）", d.Reason)
	}
	if d, _ := EvaluateAssetGateInputs(nil, allow24, []AssetGateInput{gateFor("ip", "10.0.9.5")}); d.Allowed {
		t.Error("白名单 10.0.0.0/24 外的 ip 10.0.9.5 被放行")
	}

	// ⑤ 域名项完全不走 CIDR 分支，语义不变（不能被这次收紧波及）。
	allowDomain := []AssetInterceptRule{rule("fuzzy_domain", ".example", true)}
	if d, _ := EvaluateAssetGateInputs(nil, allowDomain, []AssetGateInput{gateFor("domain", "a.example")}); !d.Allowed {
		t.Errorf("域名项 a.example 命中 fuzzy_domain 白名单 .example 却被拒（reason=%q）", d.Reason)
	}
	if d, _ := EvaluateAssetGateInputs(nil, allowDomain, []AssetGateInput{gateFor("domain", "a.other.test")}); d.Allowed {
		t.Error("域名项 a.other.test 不在白名单内却被放行")
	}
}

// TestF108AllowDirectionLattice 用一个小规模的确定性格点阵交叉验证
// cidrNetContains 与 cidrNetIntersects 在 allow/block 两个 mode 下的组合关系，
// 使"把 allow 换成 intersects"这种放宽在【大量】格上暴露出来。
//
// 断言的是两者之间的【逻辑蕴含】而不是硬编码期望值：
// 完全被包含 ⇒ 必定相交。所以 allow 命中集合必须是 block 命中集合的真子集
// （当规则是 10.0.0.0/16 时，"10.0.0.0/8" 这类更宽的格必然相交但不被包含，
// 于是真包含关系成立）。一旦 allow 用 intersects 实现，两个集合会【相等】，
// 本测试即 FAIL —— 这正是 F103 变异 J 的形态。
func TestF108AllowDirectionLattice(t *testing.T) {
	cands := []string{
		"10.0.0.0/8", "10.0.0.0/9", "10.0.0.0/12", "10.0.0.0/16",
		"10.0.0.0/20", "10.0.0.0/24", "10.0.0.0/25", "10.0.0.0/28", "10.0.0.0/32",
		"10.0.1.0/24", "10.0.0.128/25", "10.0.0.64/26", "0.0.0.0/0", "11.0.0.0/8",
		"10.0.0.0/15", "10.1.0.0/16", "9.0.0.0/8",
	}
	rules := []AssetInterceptRule{rule("cidr", "10.0.0.0/16", true)}

	allowSet := map[string]bool{}
	blockSet := map[string]bool{}
	notContainedButIntersecting := 0
	for _, c := range cands {
		_, _, a := MatchAssetInterceptRulesMode(rules, nil, []string{c}, nil, interceptMatchAllow)
		_, _, b := MatchAssetInterceptRulesMode(rules, nil, []string{c}, nil, interceptMatchBlock)
		allowSet[c], blockSet[c] = a, b
		if b && !a {
			notContainedButIntersecting++
		}
		if a && !b {
			t.Errorf("候选 %q: allow 命中但 block 不命中 —— 包含必蕴含相交，两个 mode 至少有一个实现错了", c)
		}
	}
	if notContainedButIntersecting == 0 {
		t.Fatal("格点阵里没有出现「相交但不被包含」的候选 —— 本测试无法区分 allow 与 block")
	}
	// allow ⊊ block：allow 必须是 block 的真子集。
	strict := false
	for c := range blockSet {
		if !allowSet[c] {
			strict = true
		}
	}
	if !strict {
		t.Fatalf("allow 命中集合与 block 命中集合完全相同 —— allow 方向很可能被放宽成了「有交集」(F103 变异 J)\nallow=%v\nblock=%v",
			allowSet, blockSet)
	}
	// 逐格核对命中数（用计数而不是 map 长度，避免把布尔值当计数）。
	ac, bc := 0, 0
	for _, c := range cands {
		if allowSet[c] {
			ac++
		}
		if blockSet[c] {
			bc++
		}
	}
	t.Logf("格点阵：%d 个候选，allow 命中 %d，block 命中 %d，「相交但不被包含」%d 例",
		len(cands), ac, bc, notContainedButIntersecting)
}
