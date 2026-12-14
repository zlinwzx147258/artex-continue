package db

import (
	"net"
	"testing"
)

// F68：CIDR 规则的「网段候选」判定（包含 + 重叠）。
//
// 缺陷：matchOne 的 case "cidr" 对每个候选只做 net.ParseIP + ipnet.Contains —— 判的是
// 「这个【地址】是否落在规则网段内」。而 kind=cidr 的待检输入（任务 scope / 白名单）在
// 候选里是【CIDR 文本】本身（scopeGateInputFor 把 p.Net 原文放进 IP/ServiceIP），
// net.ParseIP("100.65.7.0/24") == nil → 这类候选在 CIDR 规则下此前【完全不参与判定】。
//
// 于是留下两个 fail-open 洞，本文件逐条钉住：
//  1. 拦截方向：被禁网段可以用一个「偏移的父网段」整体登记进来（见 TestF68CIDRBlockGateOverlap）；
//  2. 白名单方向：allow 规则网段内的一小块，可以放行一个越界的更大网段。
func TestF68CIDRNetIntersects(t *testing.T) {
	mustNet := func(s string) *net.IPNet {
		_, n, err := net.ParseCIDR(s)
		if err != nil {
			t.Fatalf("ParseCIDR(%q): %v", s, err)
		}
		return n
	}
	cases := []struct {
		a, b string
		want bool
	}{
		// 相等
		{"100.65.0.0/24", "100.65.0.0/24", true},
		// 被包含（规则粗、候选细）→ 必须命中
		{"100.65.0.0/16", "100.65.7.0/24", true},
		{"127.0.0.0/8", "127.0.0.1/32", true},
		// 包含（规则细、候选粗）→ 候选覆盖了被禁的一小块，取保守语义必须命中
		{"100.65.7.128/25", "100.65.7.0/24", true},
		{"100.65.0.0/24", "100.65.0.0/16", true},
		// 部分重叠（互相都不含对方的网络地址）→ 必须命中
		{"100.65.0.0/23", "100.65.1.0/24", true},
		{"100.65.7.128/25", "100.65.7.0/25", false}, // 同 /25 但不同网段，不相交
		// 不相交 → 必须【不】命中（否则正常目标被误拦）
		{"100.65.0.0/24", "100.65.7.0/24", false},
		{"100.65.0.0/24", "198.51.100.0/24", false},
		{"192.168.0.0/16", "10.0.0.0/8", false},
		// 地址族不同 → 永不相交
		{"127.0.0.0/8", "::1/128", false},
		{"2001:db8::/32", "10.0.0.0/8", false},
		// IPv6 自身关系
		{"2001:db8::/32", "2001:db8:1::/48", true},
		{"2001:db8::/32", "2001:db9::/48", false},
	}
	for _, c := range cases {
		got := cidrNetIntersects(mustNet(c.a), mustNet(c.b))
		if got != c.want {
			t.Errorf("cidrNetIntersects(%s, %s) = %v, want %v", c.a, c.b, got, c.want)
		}
		// 关系是对称的。
		if rev := cidrNetIntersects(mustNet(c.b), mustNet(c.a)); rev != c.want {
			t.Errorf("cidrNetIntersects(%s, %s) = %v, want %v（对称性）", c.b, c.a, rev, c.want)
		}
	}
	// nil 安全：畸形规则/候选不得 panic、不得判成命中。
	if cidrNetIntersects(nil, mustNet("10.0.0.0/8")) || cidrNetIntersects(mustNet("10.0.0.0/8"), nil) {
		t.Fatal("nil 网段不得判定为相交")
	}
}

// cidrCandidateNet 只接受标准裸 CIDR 文本；畸形串与非网段文本一律返回 nil（保持不命中，
// 不制造「写畸形串就绕过 CIDR 规则」的降级通道）。
func TestF68CIDRCandidateNetParsing(t *testing.T) {
	ok := map[string]string{
		"100.65.7.0/24":   "100.65.7.0/24",
		"10.0.0.0/7":      "10.0.0.0/7",
		"10.0.0.1/8":      "10.0.0.0/8", // 主机位归一化到网络地址
		"::/0":            "::/0",
		"2001:db8::1/48":  "2001:db8::/48",
		"  100.65.0.0/24": "100.65.0.0/24", // 允许外围空白
	}
	for in, want := range ok {
		n := cidrCandidateNet(in)
		if n == nil || n.String() != want {
			t.Errorf("cidrCandidateNet(%q) = %v, want %s", in, n, want)
		}
	}
	for _, bad := range []string{
		"", "   ", "10.0.0.0/99", "10.0.0.0/-1", "10.0.0.0/8/8", "10.0.0.0", "not-a-cidr",
		"http://10.0.0.0/8", "10.0.0.0 /8", "10.0.0.0/8 10.0.0.0/9", "203.0.113.5",
	} {
		if n := cidrCandidateNet(bad); n != nil {
			t.Errorf("cidrCandidateNet(%q) = %v, want nil", bad, n)
		}
	}
}

// 拦截方向：被禁网段不能靠「登记一个包含它的更大网段」整体绕过。
//
// 最小复现（算术已核）：规则 cidr 100.65.7.128/25（禁 .128-.255），
// 候选 "100.65.7.0/24" 的网络地址 100.65.7.0【不在】规则内（旧逻辑判不中），
// 但候选覆盖 .128-.255 整个被禁段 —— 修复后必须命中。
func TestF68CIDRBlockGateOverlap(t *testing.T) {
	block := []AssetInterceptRule{rule("cidr", "100.65.7.128/25", true)}

	for _, cand := range []string{
		"100.65.7.0/24",   // 覆盖被禁段（含而不被含）
		"100.65.7.128/25", // 完全相等
		"100.65.7.200/32", // 真子集（单地址）
		"100.65.0.0/16",   // 粗粒度父网段
	} {
		if d := EvaluateAssetGate(block, nil, nil, []string{cand}, nil); d.Allowed {
			t.Errorf("网段候选 %q 与拦截段 100.65.7.128/25 有交集，必须被拒绝", cand)
		}
	}

	// 回归：与拦截段无交集的网段必须照常放行（正常目标不能被误拦）。
	for _, cand := range []string{
		"100.65.7.0/25",  // 100.65.7.0-127，与 .128/25 恰好相邻不相交
		"100.65.0.0/24",  // 第三段不同
		"198.51.100.0/24", // TEST-NET-2
		"192.0.2.0/24",    // TEST-NET-1
		"10.0.0.0/8",
	} {
		if d := EvaluateAssetGate(block, nil, nil, []string{cand}, nil); !d.Allowed {
			t.Errorf("网段候选 %q 与拦截段无交集，不应被拒绝: %s", cand, d.Reason)
		}
	}

	// 单 IP 判定（旧的正确路径）必须完全不变。
	for _, ip := range []string{"100.65.7.200", "100.65.7.255", "100.65.7.128"} {
		if d := EvaluateAssetGate(block, nil, nil, []string{ip}, nil); d.Allowed {
			t.Errorf("IP %s 落在拦截段内，必须被拒绝", ip)
		}
	}
	for _, ip := range []string{"100.65.7.0", "100.65.7.127", "100.65.8.1"} {
		if d := EvaluateAssetGate(block, nil, nil, []string{ip}, nil); !d.Allowed {
			t.Errorf("IP %s 不在拦截段内，不应被拒绝: %s", ip, d.Reason)
		}
	}
}

// 白名单方向：allow 规则必须只放行【完全落在其内】的网段。
//
// 修复前：allow cidr 10.0.0.0/8、scope cidr 10.0.0.0/7 —— 候选 10.0.0.0/7 的
//   …/7 文本被 ParseIP 拒掉，看似「不命中白名单」应被拒；真正危险的是反例：
// allow 10.0.0.0/8 而候选网段的【网络地址】恰好落在白名单里，越界部分被一并放行。
// 这里用 10.0.0.0/7（覆盖 10.0.0.0-11.255.255.255）钉住「重叠≠被包含 → 不放行」。
func TestF68CIDRAllowGateRequiresContainment(t *testing.T) {
	allow := []AssetInterceptRule{rule("cidr", "10.0.0.0/8", true)}

	// 完全落在白名单内的网段 → 放行。
	for _, cand := range []string{"10.1.2.0/24", "10.0.0.0/8", "10.255.255.0/24"} {
		if d := EvaluateAssetGate(nil, allow, nil, []string{cand}, nil); !d.Allowed {
			t.Errorf("网段 %q 完全落在白名单 10.0.0.0/8 内，应放行: %s", cand, d.Reason)
		}
	}
	// 比白名单大 / 只部分重叠 → 必须拒绝（越界部分不能被放行）。
	for _, cand := range []string{
		"10.0.0.0/7", // 覆盖 11.0.0.0/8 —— 越界
		"0.0.0.0/0",  // 全网
		"10.0.0.0/9", // 仍在 /8 内，其实应放行 —— 见下方单独断言
	} {
		if cand == "10.0.0.0/9" {
			continue
		}
		if d := EvaluateAssetGate(nil, allow, nil, []string{cand}, nil); d.Allowed {
			t.Errorf("网段 %q 越出白名单 10.0.0.0/8，必须拒绝", cand)
		}
	}
	// 真子集（/9）完全落在白名单内 → 放行。
	if d := EvaluateAssetGate(nil, allow, nil, []string{"10.0.0.0/9"}, nil); !d.Allowed {
		t.Errorf("网段 10.0.0.0/9 完全落在白名单内，应放行: %s", d.Reason)
	}
	// 无交集 → 拒绝。
	if d := EvaluateAssetGate(nil, allow, nil, []string{"192.0.2.0/24"}, nil); d.Allowed {
		t.Error("网段 192.0.2.0/24 不在白名单内，必须拒绝")
	}
}

// 端到端：走完整闸门入口（AssetGateCandidates → EvaluateAssetGateInputs），
// 覆盖 scopeCIDR 实际产生的候选形态（ip=网络地址 + ServiceIP=CIDR 原文）。
func TestF68GateInputsCIDROverlapEndToEnd(t *testing.T) {
	block := []AssetInterceptRule{rule("cidr", "100.65.7.128/25", true)}

	// scopeGateInputFor 对 kind=cidr 的产物：IP=地址、ServiceIP=规范 CIDR 原文。
	d, idx := EvaluateAssetGateInputs(block, nil, []AssetGateInput{
		{IP: "100.65.7.0", ServiceIP: "100.65.7.0/24"},
	})
	if d.Allowed || idx != 0 {
		t.Fatalf("覆盖被禁段的 CIDR 输入必须被拒, allowed=%v idx=%d", d.Allowed, idx)
	}

	// 正常 CIDR（与拦截段无交集）必须放行。
	d, idx = EvaluateAssetGateInputs(block, nil, []AssetGateInput{
		{IP: "198.51.100.0", ServiceIP: "198.51.100.0/24"},
	})
	if !d.Allowed {
		t.Fatalf("与拦截段无交集的 CIDR 必须放行, idx=%d reason=%s", idx, d.Reason)
	}

	// 命中值仍应是候选原文，便于给出可读原因（不改变 Reason 语义）。
	if r, v, ok := MatchAssetInterceptRules(block, nil, []string{"100.65.7.0/24"}, nil); !ok || v != "100.65.7.0/24" {
		t.Fatalf("命中值应为候选原文 100.65.7.0/24, got %q ok=%v rule=%+v", v, ok, r)
	}
}

// 边界：畸形 CIDR 候选不得命中规则，也不得让闸门 panic。
func TestF68MalformedCIDRCandidateDoesNotHit(t *testing.T) {
	block := []AssetInterceptRule{rule("cidr", "100.65.0.0/16", true)}
	for _, cand := range []string{
		"100.65.0.0/99", "100.65.0.0/", "/24", "100.65.0.0/24/24",
		"http://100.65.1.1/8", "100.65.0.0 /16", "100.65.0.0/abc",
	} {
		if _, _, ok := MatchAssetInterceptRules(block, nil, []string{cand}, nil); ok {
			t.Errorf("畸形候选 %q 不得命中 CIDR 规则", cand)
		}
	}
}
