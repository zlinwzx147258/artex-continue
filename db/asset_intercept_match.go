package db

import (
	"fmt"
	"net"
	"strings"
)

// 资产拦截规则的匹配/执行层。asset_intercept.go 只负责规则存储，这里负责把
// 「目标资产」的域名/IP/URL 与启用中的规则做匹配。供 agent 工具（add_intent、
// insert_assets）在下发意图 / 插入资产前调用，命中则拒绝。

// AssetInterceptKindLabel 返回 kind 的中文标签，用于给 agent 的说明消息。
func AssetInterceptKindLabel(kind string) string {
	switch kind {
	case "exact_domain":
		return "域名(全等)"
	case "exact_ip":
		return "IP(全等)"
	case "exact_url":
		return "URL(全等)"
	case "fuzzy_domain":
		return "域名(模糊)"
	case "fuzzy_ip":
		return "IP(模糊)"
	case "fuzzy_url":
		return "URL(模糊)"
	case "cidr":
		return "CIDR 网段"
	}
	return kind
}

// Reason 返回一条可读的命中原因，形如：命中资产拦截规则 [域名(模糊): .gov.cn]（备注）。
func (r AssetInterceptRule) Reason() string {
	s := fmt.Sprintf("命中资产拦截规则 [%s: %s]", AssetInterceptKindLabel(r.Kind), r.Pattern)
	if note := strings.TrimSpace(r.Note); note != "" {
		s += "（" + note + "）"
	}
	return s
}

// ipMatchCandidates 返回参与 IP 类规则（exact_ip / fuzzy_ip / cidr）匹配的候选串：
// 原有 ips 之外，再补上「domain 原文本身是 IP 变体写法」时归一化出来的规范 IP。
//
// 为什么必须补：a.interceptCandidates() 只对 URL 的 host 做归一化，而 legacy 行
// （种子/同步早期落库）可能把 0x7f.0.0.1 这类变体写在 domain 列里，URL 为空 ——
// 匹配阶段直接比较 assets.domain 原文，cidr / exact_ip 规则全部落空，等于已落库的
// 禁止目标仍可被引擎使用。这里补一次归一化尝试，语义由 assetDomainIPCandidates
// 约束（畸形写法不进 IP 候选，不制造新的降级通道）。
//
// 该函数只被 IP 类 kind 调用：域名类规则(exact_domain/fuzzy_domain)保持只比原文，
// 改动面因此被限制在 IP 匹配这一条路径上。
//
// F53(R29 实测) 修正：domains 里的「单标签纯数字」（"2130706433" / "1"）【不再】被
// 跳过。原实现刻意豁免它们，理由写在 f6_asset_gate_hardening_test.go 里 ——
// 「脏数据风险 > 收益，该形态到不了真实目标」。R29 实测证伪了后半句：Go resolver 拒绝
// 整数 host，但 curl/浏览器按 inet_aton 语义解析，http://2130706433/ 真的连到
// 127.0.0.1，而 ARTEX 的流量与工具就是 curl 语义。于是 domain 形态（POST /api/assets
// 的 root_domain、insert_assets、BoundDomains）能确定性绕过「禁打回环/内网」这条
// 授权边界，写入闸门与落库后复核同时失效。
//
// 为什么在【这里】收紧而不是只改各调用方的候选提取：候选提取目前有【三份】——
// db.AssetGateCandidates、Asset.interceptCandidates、agent.assetInterceptCandidates
// （agent/tools_insert.go）。只改其中一两份，第三份就是现成的绕过入口。匹配层是三者
// 的公共下游，在这里收紧才没有副本残留（另两份也已同步归一化，属防御性重复）。
// 代价是名为 "12345" 的内网主机名会被 IP 规则按 0.0.48.57 判定而可能被拒 ——
// 闸门是授权边界，fail-closed 优于留一条真能打到内网的通道。
//
// ips 路径同样要归一化：显式 ip 字段/legacy 行可能是 0x7f.0.0.1、127.0.0.1.、
// ::7f00:1 这类变体写法，net.ParseIP 对它们要么返回 nil 要么给出 IPv6 写法，
// exact_ip/fuzzy_ip/cidr 都会落空。这里为每条 ips 追加一个【规范 IP 字面量】候选
// （原文保留，fuzzy_ip 的子串语义不变）；normalizeIPLiteral 只在确实解析出 IP 时
// 才返回，畸形写法不产生任何候选，不留降级通道。
func ipMatchCandidates(domains, ips []string) []string {
	out := make([]string, 0, len(ips)+len(domains))
	for _, ip := range ips {
		out = append(out, ip)
		if canon := normalizeIPLiteral(ip); canon != "" && canon != strings.TrimSpace(ip) {
			out = append(out, canon)
		}
	}
	for _, d := range domains {
		out = append(out, assetDomainIPCandidates(d)...)
	}
	return out
}

// normalizeIPLiteral 把一个候选串按 IP 归一化，返回规范字面量（不是 IP 时返回 ""）。
// 单标签整数("2130706433")在此【照常】归一化：ips 路径上的它就是 inet_aton 写法，
// 语义上确实指向 127.0.0.1，豁免它等于留一条回环绕过。
func normalizeIPLiteral(s string) string {
	ip, lit, ok := NormalizeURIHostIP(s)
	if !ok || ip == nil {
		return ""
	}
	return lit
}

// interceptMatchMode 决定「网段候选」（候选串本身是 CIDR 文本）与规则网段的关系如何算命中。
//
// 为什么必须区分方向：闸门两侧的 fail-closed 方向是【相反】的。
//   - 拦截(block)方向：命中 = 拒绝。要保守 → 只要有交集就拒绝（覆盖包含与部分重叠）；
//   - 白名单(allow)方向：命中 = 放行。要保守 → 只有候选【完全落在】规则网段内才放行。
//
// 用同一套「有交集即命中」会让白名单 bug 得最严重：allow 10.0.0.0/8 时，
// 候选 10.0.0.0/7（覆盖到 11.x）与白名单有交集 → 判「命中白名单」→ 放行整个 /7，
// 越界的 11.0.0.0/8 被一并授权（已由 TestF68CIDRAllowGateRequiresContainment 钉住）。
type interceptMatchMode int

const (
	// interceptMatchBlock：拦截方向 —— 网段候选与规则网段有交集即命中（fail-closed 拒绝）。
	interceptMatchBlock interceptMatchMode = iota
	// interceptMatchAllow：白名单方向 —— 只有网段候选完全被规则网段包含才命中（fail-closed 放行）。
	interceptMatchAllow
)

// exactDomainHit 判断解析后的域名候选是否命中 exact_domain 规则，方向敏感。
//
// F160/R108 缺口 1/5：拦截方向（block）必须把尾点当成同一个名字。尾点在 DNS 里只是
// 根域分隔符，`localhost.` 与 `localhost` 语义完全相同（实测 net.LookupHost 两者都
// 返回 [127.0.0.1 ::1]，curl `http://localhost./` 也真的连回环），而此前这里是裸
// EqualFold："localhost." ≠ "localhost" ⇒ 改三个字符就能绕过内置的 exact_domain
// localhost。修在匹配层而不是往规则表加一条 localhost.：尾点的组合无穷（还有大小写、
// 多种来源、URL 形态），枚举补不全 —— 与 R89「结构化判定优于穷举」同一教训。
//
// 白名单方向（allow）刻意【不】剥尾点：白名单的 fail-closed 方向与拦截相反，命中即放行，
// 多一个等价写法就是多一次授权。`a.com.` 不在白名单 `a.com` 内 ⇒ 拒绝（保守），
// 代价只是操作者少填一种写法；而拦截方向漏一个写法就是一次真实的绕过。两个方向都取
// 「宁可少授权 / 宁可多拒绝」，因此两侧行为不同是有意的（R108 的白名单探针已钉住）。
func exactDomainHit(candidate, pattern string, mode interceptMatchMode) bool {
	c := strings.TrimSpace(candidate)
	p := strings.TrimSpace(pattern)
	if strings.EqualFold(c, p) {
		return true
	}
	if mode == interceptMatchBlock {
		return gateHostEqual(c, p)
	}
	return false
}

// unspecifiedAddressHit 判断候选里是否出现【未指定地址】(0.0.0.0 / ::)，返回第一个
// 命中的候选原文。只对拦截(block)方向生效。
//
// F171（R114 报的 guard 一致性缺口）：F160 把这个守卫只写进 case "cidr"，于是同一批
// 候选在【同类规则】下得出两种结论 —— `cidr 192.0.2.0/24` 拦下 `::`（本守卫不依赖
// 规则网段），而 `exact_ip 0.0.0.0` 对 `::` 放行。两条规则表达的都是「这个地址不许打」，
// 规则种类不该改变结论。
//
// 为什么守卫属于【每一个比较地址的 kind】而不是只属于 cidr：未指定地址不是「候选与某个
// pattern 的关系」（那是 CIDR 交集/包含判定的语义），它是【地址自身的属性】——连它等于
// 连本机（实测 `net.Dial("tcp","0.0.0.0:P")` 被 Go 改写成回环 local=127.0.0.1:P，Windows
// 上 `[::]:P` 与之同族同义），与 F160 把 fe80::/10 落地成规则同一个道理。任何按地址比较
// 的规则都必须看得见它，否则「选哪种 kind」本身就是绕过开关。
//
// 跨写法判定是【必须的】：当 pattern 与候选是同一个字面量时，普通字符串比较本来就会命中，
// 缺守卫只在「一种写法要代表同一个地址」时显形（`exact_ip 0.0.0.0` vs 候选 `::`）。
//
// 白名单方向(allow)刻意【不】适用本守卫：allow 命中即授权，与 F160「白名单不享尾点归一化」
// 同一取舍 —— 只授权操作者真的写下过的字面量，等价写法一律拒绝（两个方向的保守方向相反）。
// 这同时保持 F108 钉住的「非 CIDR 分支的命中判定不受 mode 影响」：普通地址的 exact/fuzzy
// 命中结果仍与 mode 无关，本守卫只在 block 方向追加一个拒绝结论。
func unspecifiedAddressHit(cands []string, mode interceptMatchMode) (string, bool) {
	if mode != interceptMatchBlock {
		return "", false
	}
	for _, raw := range cands {
		if pip := net.ParseIP(strings.TrimSpace(raw)); pip != nil && pip.IsUnspecified() {
			return raw, true
		}
	}
	return "", false
}

// matchOne 判断单条启用规则是否命中给定的域名/IP/URL 候选串，返回命中的具体值。
func matchOne(r AssetInterceptRule, domains, ips, urls []string, mode interceptMatchMode) (string, bool) {
	p := strings.TrimSpace(r.Pattern)
	if p == "" {
		return "", false
	}
	switch r.Kind {
	case "exact_domain":
		for _, d := range domains {
			// F160/R108 缺口 1/5：拦截方向比较前统一【剥一个尾点】。尾点在 DNS 里只是
			// 根域标记，`localhost.` 与 `localhost` 是同一个名字（实测 net.LookupHost
			// 两者都返回 127.0.0.1/::1，curl 也真的连回环），而此前这里是裸 EqualFold：
			// "localhost." ≠ "localhost" ⇒ 改三个字符就绕过内置规则。
			// 规范化而不是往规则表里加 localhost.：尾点组合无穷（大小写/多来源/IP 变体），
			// 枚举永远补不全 —— 与 R89「结构化判定优于穷举」同一教训。
			if exactDomainHit(d, p, mode) {
				return d, true
			}
		}
	case "exact_ip":
		cands := ipMatchCandidates(domains, ips)
		// F171：未指定地址守卫，与 case "cidr" 共用同一份判定（见 unspecifiedAddressHit）。
		// 此前这里只有裸字符串比较，于是 `exact_ip 0.0.0.0` 放行候选 `::`，而等价的
		// `cidr` 规则拦下它 —— 同类规则两种结论（R114 报的缺口）。
		if raw, ok := unspecifiedAddressHit(cands, mode); ok {
			return raw, true
		}
		for _, ip := range cands {
			if strings.TrimSpace(ip) == p {
				return ip, true
			}
		}
	case "exact_url":
		for _, u := range urls {
			if strings.TrimSpace(u) == p {
				return u, true
			}
		}
	case "fuzzy_domain":
		lp := strings.ToLower(p)
		for _, d := range domains {
			if d != "" && strings.Contains(strings.ToLower(d), lp) {
				return d, true
			}
		}
	case "fuzzy_ip":
		cands := ipMatchCandidates(domains, ips)
		// F171：与 exact_ip 同源的未指定地址守卫。fuzzy_ip 的语义是「候选串里包含
		// pattern」，`fuzzy_ip 0.0.0.0` 对候选 `::` 只是两个不同写法，字面量包含判定
		// 必然落空 —— 而它们连的是同一个地址。补守卫后「按 IP 匹配的规则」这一整类
		// 对未指定地址结论一致（见 unspecifiedAddressHit）。
		if raw, ok := unspecifiedAddressHit(cands, mode); ok {
			return raw, true
		}
		for _, ip := range cands {
			if ip != "" && strings.Contains(ip, p) {
				return ip, true
			}
		}
	case "fuzzy_url":
		lp := strings.ToLower(p)
		for _, u := range urls {
			if u != "" && strings.Contains(strings.ToLower(u), lp) {
				return u, true
			}
		}
	case "cidr":
		_, ipnet, err := net.ParseCIDR(p)
		if err != nil {
			return "", false
		}
		// F112: 白名单方向的前置守卫 —— 只要本项带着【网段候选】，它就必须被规则网段
		// 完全包含，否则整项不命中。不能只依赖下面「任一候选命中即放行」的循环：
		// kind=cidr 的 scope 会同时产出「CIDR 原文」与「该网的网络地址」两个候选，
		// 越界的更大网段正是靠后一个候选（网络地址落在白名单内）蒙混过关的。
		// 见 cidrCandidateExceedsAllow 的说明。
		cands := ipMatchCandidates(domains, ips)
		// F160/R108 缺口 3：未指定地址 ::（IPv6 的 0.0.0.0）此前只在【字面量】上被漏掉。
		// 内置 0.0.0.0/8 规则覆盖未指定 IPv4，但 :: 既不在 ::1/128 也不在 ff00::/8 里，
		// 于是 allowed=true。实测 Go 对未指定地址的 dial 目标改写成回环
		// （`net.Dial("tcp","0.0.0.0:P")` → Connected local=127.0.0.1:P），Windows 上
		// `[::]:P` 与 `0.0.0.0:P` 同族同义 ⇒ 它就是一条回环通道。
		//
		// 为什么在这里按【语义】判，而不是往规则表里加一条 ::/128：规则集是可编辑/可
		// 关闭的默认值，且 v2 种子有「一次性」标记，老库不会再补种 —— 对已经关掉内置
		// 规则的部署，加种子不会生效。未指定地址是连通性语义（连它 == 连本机），
		// 正如 IP 类 kind 一律在匹配期做归一化、不要求规则里预置每一种写法。
		// F171 修正：本守卫【不再】只作用于 CIDR 类规则 —— 它已抽成
		// unspecifiedAddressHit，exact_ip / fuzzy_ip 同样调用（同类规则必须同结论）。
		if raw, ok := unspecifiedAddressHit(cands, mode); ok {
			return raw, true
		}
		if mode == interceptMatchAllow {
			if raw, exceeded := cidrCandidateExceedsAllow(ipnet, cands); exceeded {
				return raw, false
			}
		}
		// 候选已经过 ipMatchCandidates 归一化（含 v4-compatible IPv6 → IPv4），
		// 这里直接 ParseIP 即可；::7f00:1 这类字面量若不经归一化，to4()==nil、
		// String() 不出 IPv4，ipnet.Contains 会落空，而 Linux 上它连的就是 127.0.0.1。
		for _, raw := range cands {
			s := strings.TrimSpace(raw)
			if pip := net.ParseIP(s); pip != nil {
				if ipnet.Contains(pip) {
					return raw, true
				}
				continue
			}
			// F68: 【网段候选】—— 候选串本身是 CIDR 文本时必须判「网段关系」，不能判「IP 归属」。
			// net.ParseIP("100.65.7.0/25") == nil，所以这类候选此前在 CIDR 规则下【完全不参与判定】，
			// 而它恰恰是 scope（任务授权范围）最常见的形态：scopeGateInputFor 把 CIDR 原文
			// 放进 ServiceIP/ips。留下的 fail-open 洞（已用最小样例复现算术）：
			//   拦截方向：拦截 100.65.7.128/25，登记 scope 100.65.7.0/24 —— 后者的网络
			//      地址 .0 不在拦截段内（判不中），但它覆盖 .128-.255 整个被拦段 → 被禁网段
			//      可以换一个「偏移的父网段」整体登记进来，再对里面的地址发起攻击；
			//   白名单方向：allow 10.0.0.0/8 时登记 scope 10.0.0.0/7 —— 网络地址
			//      10.0.0.0 命中白名单，于是越界的 11.0.0.0/8 被一并放行（F112 已由上面的
			//      cidrCandidateExceedsAllow 守卫堵死，这里保留包含判定作为第二道）。
			// 语义（保守，fail-closed，方向敏感）：见 interceptMatchMode。
			//   block：与规则网段【有交集】即命中 —— 覆盖「输入是规则的真子集」（含）
			//          与「部分重叠」；不相交的网段照常放行（如 198.51.100.0/24 对
			//          100.65.0.0/24）。即「输入网段里存在任一地址落在拦截网段内 → 拦」。
			//   allow：只有【完全被包含】才命中 —— 只放行确实落在授权范围内部的网段，
			//          部分越界的网段一律拒绝（白名单宁可少放行，不能多授权）。
			if cnet := cidrCandidateNet(s); cnet != nil {
				if mode == interceptMatchAllow {
					if cidrNetContains(ipnet, cnet) {
						return raw, true
					}
				} else if cidrNetIntersects(ipnet, cnet) {
					return raw, true
				}
			}
			// 其余畸形/不认识写法保持不命中（与旧 net.ParseIP 行为一致，不制造新降级通道）。
		}
	}
	return "", false
}

// cidrCandidateExceedsAllow 检查候选串里是否存在【越出白名单网段】的网段候选，
// 返回第一个这样的候选原文与 true。白名单方向专用（F112）。
//
// F112 缺陷（F108 补测实测确证）：allow 判定此前与 block 共用「任一候选命中即整项
// 放行」的循环，而 scopeGateInputFor 对 kind=cidr 的 scope 会同时产出两个候选：
// IP=该 CIDR 的地址、ServiceIP=CIDR 原文。于是白名单 `allow 10.0.0.0/24` 下登记
// scope `cidr 10.0.0.0/20`（覆盖 10.0.0.0–10.0.15.255，越界）时：
//   - 候选 "10.0.0.0/20" 走网段关系 → cidrNetContains(/24, /20)=false → 不命中（正确）
//   - 候选 "10.0.0.0"    走 ipnet.Contains → 落在 /24 内 → 命中 → 【整项被放行】
//
// 实测 RegisterTaskAssetScopes({cidr,10.0.0.0/20}) 返回 err=<nil>/ScopesAdded:1，
// 越界网段落库成为授权记录与覆盖率分母 —— 方向是 fail-open，与 F68 的意图相反。
//
// 为什么收紧点是 allow 判定而不是删掉 IP 候选：那个候选本身是**对的**，它是
// exact_ip 规则的正当入口（exact_ip 10.0.0.0 命中 kind=cidr 的 scope
// 10.0.0.0/20 属正确行为），也是 block 方向判定 CIDR 规则的一部分。真正错的是
// 「把一个更宽的网段拆出地址后，让那个地址代表整个网段去获准」。
//
// 判据最小化：只在【本项带网段候选】时要求每个网段候选都被白名单完全包含
// （F68 已有语义，只是此前被 IP 候选旁路了）。不含网段候选的纯 IP 项
// （kind=ip 的 scope、普通资产 IP）与域名项因此完全不受影响，仍走
// 「任一 IP 候选命中即放行」的原有语义，交互相容性最大化。
//
// 安全方向：任一网段候选越界即整项不命中（返回 false）—— 白名单宁可少放行，
// 不能多授权。返回的 raw 只用于诊断，命中值语义不变。
func cidrCandidateExceedsAllow(rule *net.IPNet, cands []string) (string, bool) {
	if rule == nil {
		return "", false
	}
	for _, raw := range cands {
		cnet := cidrCandidateNet(strings.TrimSpace(raw))
		if cnet == nil {
			continue // 非网段候选：不是本守卫的职责，留给主循环按 IP 归属判定
		}
		if !cidrNetContains(rule, cnet) {
			return raw, true
		}
	}
	return "", false
}

// cidrCandidateNet 把一个候选串当 CIDR 文本解析，返回其【网络】。不是 CIDR 时返回 nil。
//
// 为什么要单独判：候选串可能是用户输入的 scope 原文（100.65.7.0/24、10.0.0.0/7、::/0 之类），
// net.ParseIP 对它返回 nil，于是 CIDR 规则此前完全看不见这类候选（见 matchOne case "cidr"）。
// 只接受标准 CIDR 写法：畸形串（多斜杠、掩码越界）返回 nil，保持「不命中」而【不】降级，
// 避免又开一条「写畸形串就绕过 CIDR 规则」的通道。
//
// 主机位被 net.ParseCIDR 归零（10.0.0.1/8 → 10.0.0.0/8），这正是我们应该判的网段语义：
// 授权范围是网段，不是其中某一个地址。
func cidrCandidateNet(s string) *net.IPNet {
	s = strings.TrimSpace(s)
	if s == "" || strings.ContainsAny(s, " \t\n\r") {
		return nil
	}
	// 先挡掉 URL 等含路径的候选（"http://10.0.0.0/8"）：url 形态由 fuzzy_url/exact_url 处理，
	// 这里只认裸网段文本，避免把 URL 的路径斜杠误当掩码。
	if strings.Contains(s, "://") {
		return nil
	}
	ip, ipnet, err := net.ParseCIDR(s)
	if err != nil || ipnet == nil {
		return nil
	}
	// ParseCIDR 的 ip 保留主机位、ipnet.IP 是网络地址；mask 必须与地址族匹配。
	if ip == nil {
		return nil
	}
	return ipnet
}

// cidrNetBytes 把网段归一化成 (网络地址字节, 掩码字节)：IPv4 一律 4 字节，其余 16 字节。
// 归一化的目的是让「IPv4 与 IPv6 地址族不同 → 永不相交」这件事有一个统一的长度判据，
// 而不是靠 net.IPNet.Contains 的隐式行为。
func cidrNetBytes(n *net.IPNet) (net.IP, net.IPMask) {
	if n == nil {
		return nil, nil
	}
	if v4 := n.IP.To4(); v4 != nil && len(n.Mask) == net.IPv4len {
		return v4, n.Mask
	}
	ip := n.IP.To16()
	if ip == nil || len(n.Mask) != net.IPv6len {
		return nil, nil
	}
	return ip, n.Mask
}

// cidrNetIntersects 判断两个网段是否有交集（地址族不同则不相交）。
//
// 不能用 a.Contains(b.IP) || b.Contains(a.IP)：那只覆盖「一方含另一方」，
// 漏掉「部分重叠」（如 100.65.7.0/24 与 100.65.7.128/25 —— 互相都不含对方的网络地址）。
// 判据用「公共前缀掩码下网络地址相等」：a.IP & (am & bm) == b.IP & (am & bm)。
// 对合法的连续前缀掩码，am & bm 恰是两者中较粗的那个掩码，等价于「交集非空」。
// 纯位运算、无分配、无嵌套循环，适合闸门这种每次资产写入都走的热路径。
func cidrNetIntersects(a, b *net.IPNet) bool {
	ab, am := cidrNetBytes(a)
	bb, bm := cidrNetBytes(b)
	if ab == nil || bb == nil || len(ab) != len(bb) || len(am) != len(bm) || len(ab) != len(am) {
		return false
	}
	for i := range am {
		m := am[i] & bm[i]
		if ab[i]&m != bb[i]&m {
			return false
		}
	}
	return true
}

// cidrNetContains 判断 outer 是否【完全包含】inner（同地址族、前缀不更细）。
// 用于白名单方向：只有候选网段整个落在规则网段内才允许放行。
// 不能用 net.IPNet.Contains(inner.IP)：那是「包含 inner 的【网络地址】」，
// 对 inner 比 outer 更宽的情形（10.0.0.0/7 的 10.0.0.0 落在 10.0.0.0/8 内）会误判为真。
func cidrNetContains(outer, inner *net.IPNet) bool {
	ob, om := cidrNetBytes(outer)
	ib, im := cidrNetBytes(inner)
	if ob == nil || ib == nil || len(ob) != len(ib) || len(om) != len(im) || len(ob) != len(om) {
		return false
	}
	for i := range om {
		// inner 的掩码必须不短于 outer（前缀 >= ），否则 inner 更宽，不被包含。
		if om[i]&im[i] != om[i] {
			return false
		}
		// 且 inner 的网络地址在 outer 掩码下必须与 outer 一致。
		if ob[i]&om[i] != ib[i]&om[i] {
			return false
		}
	}
	return true
}

// MatchAssetInterceptRules 返回第一条命中给定 域名/IP/URL 候选串的启用规则，及命中的具体值。
func MatchAssetInterceptRules(rules []AssetInterceptRule, domains, ips, urls []string) (AssetInterceptRule, string, bool) {
	return MatchAssetInterceptRulesMode(rules, domains, ips, urls, interceptMatchBlock)
}

// MatchAssetInterceptRulesMode 是 MatchAssetInterceptRules 的显式方向版本，供闸门的
// 白名单一侧使用（见 interceptMatchMode）。
func MatchAssetInterceptRulesMode(rules []AssetInterceptRule, domains, ips, urls []string, mode interceptMatchMode) (AssetInterceptRule, string, bool) {
	for _, r := range rules {
		if !r.Enabled {
			continue
		}
		if v, ok := matchOne(r, domains, ips, urls, mode); ok {
			return r, v, true
		}
	}
	return AssetInterceptRule{}, "", false
}

// interceptCandidates 提取一个已落库资产用于拦截匹配的 域名/IP/URL 候选串。
// URL 的 host 会被拆出并归类，使「只带 URL」的服务类资产也能被 域名/IP 规则命中。
func (a *Asset) interceptCandidates() (domains, ips, urls []string) {
	add := func(dst *[]string, s string) {
		if s = strings.TrimSpace(s); s != "" {
			*dst = append(*dst, s)
		}
	}
	// F53(R29 实测): domain 原文照旧进域名候选，额外再追加一次 IP 归一化 —— 与
	// AssetGateCandidates（asset_gate.go）的 domain/bound_domains 处理逐字同源。
	// 只归一化 URL host 是不够的：root_domain / subdomain / ip 形态的 legacy 行
	// domain 列里写 "2130706433" 时，cidr/exact_ip/fuzzy_ip 仍然全部落空，
	// 「已落库资产复核」这条路径照样可被绕过（curl 语义下它真的连 127.0.0.1）。
	// 同样不豁免单标签纯数字：闸门是授权边界，宁可误拒疑似 IP 的写法。
	addDomain := func(s string) {
		if s = strings.TrimSpace(s); s == "" {
			return
		}
		domains = append(domains, s)
		// F165：与 AssetGateCandidates 逐字同源 —— 追加「客户端同款 IDNA 规范化」的
		// 结果（net/http 在解析前跑 idna.Lookup.ToASCII，所以 `localhost。` / 全角数字
		// 在客户端侧就是 localhost / 127.0.0.1）。复核路径若不同源，同一批写法在
		// 「写入被拒」与「已落库复核」两侧结论会不一致。只做 IDNA 映射、不剥尾点
		// （剥尾点由 gateHostEqual 负责一次，避免对原串剥两个点）。
		if c := gateIDNAASCII(s); c != s {
			domains = append(domains, c)
		}
		// R123：解析器那层映射（transitional）与写入闸门逐字同源 —— 客户端 profile
		// 拒绝的 deviation 写法（local‍host）仍会被本机解析器丢掉字符后连回环。
		for _, c := range gateHostFormCandidates(s) {
			domains = append(domains, c)
			ips = append(ips, assetDomainIPCandidates(c)...)
		}
		ips = append(ips, assetDomainIPCandidates(s)...)
	}
	addDomain(a.Domain)
	addDomain(a.RootDomain)
	for _, d := range a.BoundDomains {
		addDomain(d)
	}
	add(&ips, a.IP)
	add(&urls, a.URL)
	if a.URL != "" {
		// F402 (B-03): 复用 asset_gate.go 的共享提取函数 extractURLHostCandidates，
		// 保证写入闸门与已落库复核对畸形 URL / 无括号 IPv6 / 反斜杠 authority 判定逐字一致。
		ud, ui, _ := extractURLHostCandidates(a.URL)
		for _, d := range ud {
			add(&domains, d)
		}
		for _, ip := range ui {
			add(&ips, ip)
		}
	}
	return domains, ips, urls
}

// interceptAllowCandidates returns only the primary target candidates for allowlist
// (action='allow') evaluation, preventing cross-field allowlist smuggling (F402 / B-16).
func (a *Asset) interceptAllowCandidates() (domains, ips, urls []string) {
	if a == nil {
		return nil, nil, nil
	}
	in := AssetGateInput{
		Type: a.Type,
	}
	switch a.Type {
	case "ip":
		in.IP = a.IP
	case "root_domain", "subdomain":
		in.Domain = a.Domain
	case "endpoint":
		in.URL = a.URL
	case "service":
		if a.ServiceType == "http" || strings.TrimSpace(a.URL) != "" {
			in.URL = a.URL
		} else {
			in.Domain = a.Domain
			in.IP = a.IP
		}
	default:
		in.Domain = a.Domain
		in.IP = a.IP
		in.URL = a.URL
	}
	return assetGateAllowCandidates(in)
}

// EvaluateAssetGateForAsset evaluates block rules against all candidates of a
// stored asset and allow rules strictly against its primary target identity (F402 / B-16).
func EvaluateAssetGateForAsset(blockRules, allowRules []AssetInterceptRule, a *Asset) AssetGateDecision {
	if a == nil {
		return AssetGateDecision{Allowed: true}
	}
	domains, ips, urls := a.interceptCandidates()
	if rule, _, ok := MatchAssetInterceptRules(blockRules, domains, ips, urls); ok {
		return AssetGateDecision{Allowed: false, Reason: rule.Reason()}
	}
	if hasEnabledRule(allowRules) {
		ad, ai, au := a.interceptAllowCandidates()
		if _, _, ok := MatchAssetInterceptRulesMode(allowRules, ad, ai, au, interceptMatchAllow); !ok {
			return AssetGateDecision{Allowed: false, Reason: "不在任务允许(白名单)范围内，不允许测试"}
		}
	}
	return AssetGateDecision{Allowed: true}
}

// InterceptLabel 返回资产的简短标识，用于给 agent 的说明消息。
func (a *Asset) InterceptLabel() string {
	var target string
	switch {
	case a.Domain != "":
		target = a.Domain
	case a.URL != "":
		target = a.URL
	case a.IP != "":
		target = a.IP
	default:
		target = fmt.Sprintf("#%d", a.ID)
	}
	return fmt.Sprintf("资产#%d[%s] %s", a.ID, a.Type, target)
}

// hasEnabledRule 判断规则集里是否存在任一启用规则。
func hasEnabledRule(rules []AssetInterceptRule) bool {
	for _, r := range rules {
		if r.Enabled {
			return true
		}
	}
	return false
}

// AssetGateDecision 是「先拦截后允许」闸门对一组候选串的判定结果。
type AssetGateDecision struct {
	Allowed bool
	Reason  string // 被拒原因（不含资产标识）；Allowed=true 时为空
}

// EvaluateAssetGate 执行任务级闸门判定：
//  1. 命中任一启用的 blockRules → 拒绝（拦截原因）。
//  2. 否则若 allowRules 存在启用项且都不命中 → 拒绝（不在允许范围）。
//  3. 否则放行。
//
// allowRules 为空/无启用项时，允许闸门不生效（即不启用白名单，全部放行），
// 避免「未配置允许规则」把所有资产挡掉。
func EvaluateAssetGate(blockRules, allowRules []AssetInterceptRule, domains, ips, urls []string) AssetGateDecision {
	if rule, _, ok := MatchAssetInterceptRules(blockRules, domains, ips, urls); ok {
		return AssetGateDecision{Allowed: false, Reason: rule.Reason()}
	}
	if hasEnabledRule(allowRules) {
		// 白名单方向必须用 interceptMatchAllow：只有【完全落在】允许网段内的网段候选
		// 才算命中（见 interceptMatchMode）。用「有交集即命中」会把越界的更大网段放行。
		if _, _, ok := MatchAssetInterceptRulesMode(allowRules, domains, ips, urls, interceptMatchAllow); !ok {
			return AssetGateDecision{Allowed: false, Reason: "不在任务允许(白名单)范围内，不允许测试"}
		}
	}
	return AssetGateDecision{Allowed: true}
}

// AssetInterceptHit 描述一个被闸门拒绝的资产（拦截命中 或 不在允许范围）。
type AssetInterceptHit struct {
	Asset  *Asset
	Reason string // 可读原因
}

// Describe 返回一条可读的说明：资产信息 + 原因。
func (h AssetInterceptHit) Describe() string {
	return fmt.Sprintf("%s → %s", h.Asset.InterceptLabel(), h.Reason)
}

// ListAssetInterceptRules 是 *DB 同名方法的透传，让只持有 AssetStore 的调用方
// （如 agent 工具）也能读取规则。
func (s *AssetStore) ListAssetInterceptRules() ([]AssetInterceptRule, error) {
	return s.db.ListAssetInterceptRules()
}

// CheckAssetsIntercept 按 id 载入资产，逐个执行「先拦截后允许」闸门判定，返回所有
// 被拒的资产。拦截规则 = 全局 ∪ 任务级 block；允许规则 = 任务级 allow（仅本任务）。
// 无 id 时快速返回。用全局 GetByIDs（不受任务范围过滤）以保证拦截不被 scope 削弱。
func (s *AssetStore) CheckAssetsIntercept(taskID int64, ids []int64) ([]AssetInterceptHit, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	// 规则装载统一走 AssetGateRules（asset_gate.go），与 insert_assets /
	// POST /api/assets 的闸门同源，避免三处各自拼装规则集而漂移。
	blockRules, allowRules, err := s.AssetGateRules(taskID)
	if err != nil {
		return nil, err
	}
	// 既无拦截规则、也无启用的允许规则 → 无需判定，全部放行。
	if len(blockRules) == 0 && !hasEnabledRule(allowRules) {
		return nil, nil
	}
	assets, err := s.GetByIDs(ids)
	if err != nil {
		return nil, err
	}
	var hits []AssetInterceptHit
	for _, a := range assets {
		if d := EvaluateAssetGateForAsset(blockRules, allowRules, a); !d.Allowed {
			hits = append(hits, AssetInterceptHit{Asset: a, Reason: d.Reason})
		}
	}
	return hits, nil
}
