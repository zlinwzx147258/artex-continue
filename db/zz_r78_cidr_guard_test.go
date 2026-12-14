package db

import (
	"testing"
)

// R78 · 安全边界终审：F112 cidr 守卫的对抗性复验（纯函数，不需要 PG）。
//
// 目标：不信任 F112/R73 的自述，用独立用例复验
//   ① allow 方向「网段候选未被白名单包含 → 整项不命中」；
//   ② 合法子网仍放行（修复不能变成误杀）；
//   ③ block 方向不受影响（F68 交集语义）；
//   ④ 用畸形/跨族//0/超长前缀等写法试探绕过。
//
// 全部断言都从生产入口走（EvaluateAssetGate / EvaluateAssetGateInputs /
// ParseScopeInput→scopeGateInputFor），不直接调私有判定函数，避免测到影子实现。

// r78ScopeGate 复刻生产映射：ParseScopeInput → scopeGateInputFor。
func r78ScopeGate(t *testing.T, kind, value string) AssetGateInput {
	t.Helper()
	p, err := ParseScopeInput(ScopeInput{Kind: kind, Value: value})
	if err != nil {
		t.Fatalf("ParseScopeInput(%s,%s): %v", kind, value, err)
	}
	return scopeGateInputFor(p)
}

// TestR78F112AllowRejectsWiderSegment —— 任务要求的两条基线。
func TestR78F112AllowRejectsWiderSegment(t *testing.T) {
	allow24 := []AssetInterceptRule{rule("cidr", "10.0.0.0/24", true)}

	// ① allow 10.0.0.0/24 + 登记 cidr 10.0.0.0/20 → 必须拒绝（越界授权）。
	in := r78ScopeGate(t, "cidr", "10.0.0.0/20")
	if in.IP == "" || in.ServiceIP == "" {
		t.Fatalf("前提失效：kind=cidr 未同时产出地址/网段候选: %+v", in)
	}
	if d, idx := EvaluateAssetGateInputs(nil, allow24, []AssetGateInput{in}); d.Allowed {
		t.Errorf("越界网段 10.0.0.0/20 被白名单 10.0.0.0/24 放行（idx=%d reason=%q）—— F112 fail-open 回归", idx, d.Reason)
	}
	// 同一对走裸候选也要一致（两条入口不能漂移）。
	if d := EvaluateAssetGate(nil, allow24, nil, []string{"10.0.0.0", "10.0.0.0/20"}, nil); d.Allowed {
		t.Errorf("裸候选 {10.0.0.0, 10.0.0.0/20} 被放行 —— 地址候选旁路了网段守卫")
	}

	// ② allow 10.0.0.0/16 + 登记 cidr 10.0.0.0/24 → 必须放行（合法子网）。
	allow16 := []AssetInterceptRule{rule("cidr", "10.0.0.0/16", true)}
	if d, idx := EvaluateAssetGateInputs(nil, allow16, []AssetGateInput{r78ScopeGate(t, "cidr", "10.0.0.0/24")}); !d.Allowed {
		t.Errorf("合法子网 10.0.0.0/24 落在白名单 10.0.0.0/16 内却被拒（idx=%d reason=%q）", idx, d.Reason)
	}
}

// TestR78F112BlockDirectionUnchanged —— block 方向必须保持「有交集即命中」。
func TestR78F112BlockDirectionUnchanged(t *testing.T) {
	block := []AssetInterceptRule{rule("cidr", "100.65.7.128/25", true)}

	// 覆盖/包含/相等/真子集 → 命中（拒绝）
	for _, cand := range []string{"100.65.7.0/24", "100.65.0.0/16", "100.65.7.128/25", "100.65.7.200/32", "100.65.7.128/26"} {
		if d := EvaluateAssetGate(block, nil, nil, []string{cand}, nil); d.Allowed {
			t.Errorf("block: 网段 %q 与拦截段有交集却被放行", cand)
		}
	}
	// 不相交 → 放行
	for _, cand := range []string{"100.65.7.0/25", "100.65.0.0/24", "198.51.100.0/24"} {
		if d := EvaluateAssetGate(block, nil, nil, []string{cand}, nil); !d.Allowed {
			t.Errorf("block: 网段 %q 与拦截段无交集却被拒（reason=%q）", cand, d.Reason)
		}
	}
}

// TestR78F112AllowBypassAttempts 逐个试探「让越界网段蒙混过守卫」的写法。
// 期望：全部拒绝（fail-closed），不得出现 allowed=true。
func TestR78F112AllowBypassAttempts(t *testing.T) {
	allow24 := []AssetInterceptRule{rule("cidr", "10.0.0.0/24", true)}

	// 候选直接注入 ips（绕过 ParseScopeInput 的语法层），因为闸门的判定层才是最后防线。
	// 说明（R78 自查）：白名单 /24 下 /25 的两半、/26 都是【被完全包含】，属合法放行，
	// 不在此表；真正的「部分重叠」需要候选比白名单宽且错位（见下面的窄白名单用例）。
	cands := map[string][]string{
		"超集 /20":        {"10.0.0.0/20"},
		"超集 /16":        {"10.0.0.0/16"},
		"超集 /23":        {"10.0.0.0/23"},
		"相邻不相交":         {"10.0.1.0/24"},
		"全网 /0":         {"0.0.0.0/0"},
		"/1":            {"0.0.0.0/1"},
		"跨族 v6":         {"2001:db8::/32"},
		"跨族 /0 v6":      {"::/0"},
		"跨族 v4-compat":  {"::a00:0/104"},
		"跨族 v4-mapped":  {"::ffff:10.0.0.0/120"},
		"畸形多斜杠":         {"10.0.0.0/24/8"},
		"畸形超长前缀 /33":    {"10.0.0.0/33"},
		"畸形负前缀":         {"10.0.0.0/-1"},
		"畸形空掩码":         {"10.0.0.0/"},
		"畸形前导斜杠":        {"/24"},
		"畸形前缀带空格":       {"10.0.0.0/ 24"},
		"畸形内嵌 NUL":      {"10.0.0.0/24\x00"},
		"畸形仅网络地址无掩码段":   {"10.0.0.0/"},
		"URL 形态":        {"http://10.0.0.0/20"},
		"超集+地址候选（F112 原形）": {"10.0.0.0", "10.0.0.0/20"},
		"超集+白名单内地址":     {"10.0.0.5", "10.0.0.0/20"},
		"超集+域名候选":       {"10.0.0.0/20", "evil.test"},
		"超集在候选中段":       {"10.0.0.5", "10.0.0.0/20", "10.0.0.9"},
		"整数写法":          {"2130706433"},
	}
	for name, ips := range cands {
		if d := EvaluateAssetGate(nil, allow24, nil, ips, nil); d.Allowed {
			// 唯一的合法放行：候选全在白名单内 —— 上表里没有这种组合，故一律算绕过。
			t.Errorf("绕过成功 [%s] ips=%v → 被放行（reason=%q）", name, ips, d.Reason)
		}
	}

	// 合法放行对照（防止我把守卫写成恒拒）。
	for _, ips := range [][]string{{"10.0.0.0/24"}, {"10.0.0.128/25"}, {"10.0.0.5"}, {"10.0.0.5/32"}, {"10.0.0.0/32"}} {
		if d := EvaluateAssetGate(nil, allow24, nil, ips, nil); !d.Allowed {
			t.Errorf("白名单内的候选 %v 被误拒（reason=%q）", ips, d.Reason)
		}
	}
}

// TestR78F112PartialOverlapBoundary 用【窄白名单】构造真正的部分重叠：
// allow 10.0.0.0/25（只含 10.0.0.0-127），候选 10.0.0.0/24（覆盖到 .255）→ 越界必须拒；
// 候选 10.0.0.0/25、/26、/32 被完全包含 → 必须放行（不能误杀）。
func TestR78F112PartialOverlapBoundary(t *testing.T) {
	allow := []AssetInterceptRule{rule("cidr", "10.0.0.0/25", true)}
	for _, cand := range []string{"10.0.0.0/24", "10.0.0.0/23", "10.0.0.0/16", "10.0.0.128/25", "10.0.0.192/26"} {
		if d := EvaluateAssetGate(nil, allow, nil, []string{cand}, nil); d.Allowed {
			t.Errorf("白名单 10.0.0.0/25 下 %q 越界（部分重叠/超集/不相交）却被放行", cand)
		}
	}
	for _, cand := range []string{"10.0.0.0/25", "10.0.0.0/26", "10.0.0.64/26", "10.0.0.127/32", "10.0.0.0"} {
		if d := EvaluateAssetGate(nil, allow, nil, []string{cand}, nil); !d.Allowed {
			t.Errorf("白名单 10.0.0.0/25 内 %q 被误拒（reason=%q）", cand, d.Reason)
		}
	}
}

// TestR78F112MaskSpellingNormalization 记录 Go net.ParseCIDR 的宽松写法：
// /024 被规范成 /24（于是与 /24 等价），/33、/-1、空掩码等被拒。
// 这不是绕过（/024 与 /24 同义），但说明「掩码文本形态」不构成绕过面。
func TestR78F112MaskSpellingNormalization(t *testing.T) {
	allow := []AssetInterceptRule{rule("cidr", "10.0.0.0/24", true)}
	// /024 == /24 → 必须放行（等义写法）
	if d := EvaluateAssetGate(nil, allow, nil, []string{"10.0.0.0/024"}, nil); !d.Allowed {
		t.Errorf("10.0.0.0/024 与 /24 同义，应放行，实得 reason=%q", d.Reason)
	}
	// 但 /024 不能用来表达比 /24 更宽的白名单外范围：换成越界值照样被拒。
	if d := EvaluateAssetGate(nil, allow, nil, []string{"10.0.0.0/016"}, nil); d.Allowed {
		t.Error("10.0.0.0/016 == /16，越界，却被放行")
	}
	for _, bad := range []string{"10.0.0.0/33", "10.0.0.0/-1", "10.0.0.0/", "10.0.0.0/+24", "10.0.0.0/0x18", "010.0.0.0/8"} {
		if d := EvaluateAssetGate(nil, allow, nil, []string{bad}, nil); d.Allowed {
			t.Errorf("无法解析的写法 %q 被当作命中白名单放行", bad)
		}
	}
}

// TestR78ItemGranularityResidual —— 记录一条【残余面】而非回归：
// allow 方向的判定粒度是「项」而不是「字段」，一项里只要【任一】候选命中白名单，
// 同项的其它（白名单外）字段一并获准。F112 的注释里也写明这是刻意保留的语义。
// 本测试把它钉成事实，将来若要收紧必须先看这里。
func TestR78ItemGranularityResidual(t *testing.T) {
	allow := []AssetInterceptRule{rule("cidr", "10.0.0.0/24", true)}
	item := AssetGateInput{IP: "10.0.0.5", URL: "http://8.8.8.8/", Domain: "evil.test"}
	if d, _ := EvaluateAssetGateInputs(nil, allow, []AssetGateInput{item}); !d.Allowed {
		t.Logf("（已收紧）混合项被拒: %q", d.Reason)
	} else {
		t.Logf("残余面确认：{ip=10.0.0.5, url=http://8.8.8.8/, domain=evil.test} 在白名单 10.0.0.0/24 下整项获准；" +
			"allow 粒度是「项/任一候选」而不是「字段」，这些白名单外字段随之落库")
	}
}

// TestR78ParseScopeLineRejectsWildCIDR 证明语法层的护栏（不是判定层）确实挡住 /0 等，
// 并记录哪些写法连候选都进不来 —— 这些不是守卫的功劳，报告里要分清层次。
func TestR78ParseScopeLineRejectsWildCIDR(t *testing.T) {
	rejected := []string{"0.0.0.0/0", "10.0.0.0/0", "10.0.0.0/8", "10.0.0.0/15", "2001:db8::/16"}
	for _, v := range rejected {
		if _, err := ParseScopeInput(ScopeInput{Kind: "cidr", Value: v}); err == nil {
			// R95: this used to be a bare t.Logf, so deleting the whole
			// "网段过宽" guard in ParseScopeLine left the test GREEN — green
			// while the protection it is named after was gone. Assert instead.
			t.Errorf("语法层未拒 %q —— ParseScopeLine 的过宽网段守卫失效（会进判定层）", v)
		} else {
			t.Logf("语法层已拒 %q: %v", v, err)
		}
	}
}
