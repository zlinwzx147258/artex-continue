package db

import (
	"database/sql"
	"fmt"
	"net"
	"net/url"
	"strconv"
	"strings"

	"golang.org/x/net/idna"
)

// 资产闸门（资产拦截规则 / 任务级白名单）的公共层。
//
// 这里集中三件此前散落多处、且已经出现漂移的安全判定逻辑：
//  1. URL host 的 IP 归一化（inet_aton 系整数/八进制/十六进制写法）；
//  2. 「待落库资产输入项」→ 域名/IP/URL 候选串的提取；
//  3. 闸门规则集的装载（全局内置黑名单 ∪ 任务级 block + 任务级 allow）。
//
// 为什么必须下沉到 db：agent 工具（insert_assets）、服务端 HTTP 资产录入
// （POST /api/assets）、以及对已落库资产的复核（Asset.interceptCandidates）
// 都要做同一次判定。任何一份副本落后，都等于给「绕过闸门写资产」留一条路
// （OCR 缺陷：http://2130706433/ 这类 host 不被识别成 IP → CIDR/精确 IP 规则
// 全部不命中）。判定逻辑只能有一份实现。

// AssetGateInput 是一条「待落库资产」里与拦截判定相关的字段。
// 它同时被 agent 的 assetInputItem 和 server 的 POST /api/assets 条目映射而来，
// 字段名与落库入参保持一致，避免两边各自解释「哪些字段算目标」。
type AssetGateInput struct {
	Type         string
	Domain       string
	BoundDomains []string
	IP           string
	ServiceIP    string
	URL          string
	RecordType   string
	RecordValue  []string
}

// AssetGateCandidates 提取一条待落库资产输入项的 域名/IP/URL 候选串，用于资产拦截匹配。
// URL 的 host 会拆出归类，使「只带 URL」的服务/端点资产也能被 域名/IP 规则命中。
//
// malformed 为 true 表示该项里存在「疑似 IP 但解析失败」的写法（256.0.0.1 /
// 1.2.3.4.5 / 0x0x1）。这类写法既不进 ips 也不进 domains —— 静默丢弃本身是错的：
// NormalizeURIHostIP 的契约明写「调用方应整条拒绝而不是降级成域名匹配」，而只丢弃
// 候选会让这一条输入的**其余字段**（domain / ip / url 原文）照常参与判定，url 规则
// 也仍然可见，于是「畸形写法被拒」变成了「畸形写法被忽略」。调用方必须据此整条拒绝
// （见 EvaluateAssetGateInputs）；本函数只负责报告事实，不替调用方做决定。
func AssetGateCandidates(item AssetGateInput) (domains, ips, urls []string, malformed bool) {
	add := func(dst *[]string, s string) {
		if s = strings.TrimSpace(s); s != "" {
			*dst = append(*dst, s)
		}
	}
	// F53(R29 实测): domain / bound_domains 原文照旧进域名候选（域名规则语义不变），
	// 额外【再】追加一次 IP 归一化。此前只有 ips 路径归一化，domain 列里写
	// "2130706433" 时 cidr/exact_ip/fuzzy_ip 全部落空 —— 而 curl/浏览器按 inet_aton
	// 语义真的会连到 127.0.0.1，等于「禁止打回环/内网」这条授权边界可被
	// domain/bound_domains 形态整体绕过。原辩护（"该形态到不了真实目标"）已被实测证伪。
	//
	// 这里刻意【不】豁免单标签纯数字（如 "2130706433"）：闸门是安全边界，宁可把疑似
	// IP 的写法按 IP 判（代价是名为 "12345" 的内网主机名可能被 IP 规则误拒，fail-closed），
	// 也不能留一条真能打到 127.0.0.1 的通道。畸形写法（256.0.0.1 / 1.2.3.4.5）由
	// assetDomainIPCandidates 返回空，不产生候选、也不降级成域名以外的语义。
	addDomain := func(s string) {
		if s = strings.TrimSpace(s); s == "" {
			return
		}
		domains = append(domains, s)
		// F165：域名候选再追加一次「客户端同款 IDNA 规范化」的结果（仅当它确实不同）。
		// 客户端（net/http）在解析前会把 host 过一遍 idna.Lookup.ToASCII，所以
		// `localhost。`(U+3002) / `１２７.０.０.１` 在客户端侧就是 localhost / 127.0.0.1
		// ——实测 dialer 收到的 addr 已被改写、连接落在回环。原串照旧保留在 domains
		// 里（域名规则语义不变），追加的规范串只是让 exact/fuzzy 规则也能看见同一名字。
		// 用 TrimSpace+尾点剥除后的 forms 参与判定，与 canonicalGateHost 一致。
		// 用 gateIDNAASCII（【不】剥尾点）而不是 canonicalGateHost：匹配层 gateHostEqual
		// 自己会剥一个尾点，这里再剥一次就等于对原串剥了两个点 —— `localhost..` 会被
		// 判成 localhost 而被误拦（实测 LookupHost("localhost..") 是 no such host，
		// 客户端连不上）。追加的候选必须只做客户端那一层映射，让「剥尾点」只发生一次。
		if c := gateIDNAASCII(s); c != s {
			domains = append(domains, c)
		}
		// R123：解析器那层（transitional）的映射同样要成为候选，否则客户端 profile
		// 拒绝的 deviation 写法（local\u200dhost）在闸门里谁都不认识。
		for _, c := range gateHostFormCandidates(s) {
			domains = append(domains, c)
			// 该形态可能就是 IP 写法（`１２７\u200d.０.０.１` 实测连回环），
			// 所以规范串还要尝试一次 IP 归一化，否则 cidr/exact_ip 规则看不见它。
			ips = append(ips, assetDomainIPCandidates(c)...)
		}
		ips = append(ips, assetDomainIPCandidates(s)...)
		// R55 §2.3: 疑似 IP 却解析失败的写法此前只有 URL host 通道会置 malformed，
		// domain / bound_domains 通道**静默丢弃候选后照常放行** —— 于是 F84 承诺的
		// 「整条拒绝」在这两条通道上等于不存在，CIDR / 精确 IP 规则对
		// 256.0.0.1 / 1.2.3.4.5 / 0x0x1 / 99999999999999999999999 完全不生效。
		// 判据与 URL 通道逐字同源：NormalizeURIHostIP 的 `ok 但 ip==nil` 就是
		// 「自称 IP 却无法解析」，不打折扣地按畸形处理。
		if isMalformedIPLiteral(s) {
			malformed = true
		}
	}
	addDomain(item.Domain)
	for _, d := range item.BoundDomains {
		addDomain(d)
	}
	// ip / service_ip 通道同理：此前只做 add()（原文入候选）而不判畸形，
	// ip="99999999999999999999999" 于是既无 IP 候选、又不触发任何拒绝。
	addIP := func(s string) {
		if s = strings.TrimSpace(s); s == "" {
			return
		}
		ips = append(ips, s)
		if isMalformedIPLiteral(s) {
			malformed = true
		}
	}
	addIP(item.IP)
	addIP(item.ServiceIP)
	// F402 (B-04): UpsertSubdomain splits RecordValue on "," and upserts every
	// valid IP as a type='ip' asset when RecordType is A/AAAA. Inspect RecordValue
	// in the write gate so blocked/malformed resolved IPs cannot bypass AssetGateRules.
	isAddrRecord := strings.EqualFold(strings.TrimSpace(item.RecordType), "A") ||
		strings.EqualFold(strings.TrimSpace(item.RecordType), "AAAA")
	for _, rv := range item.RecordValue {
		for _, part := range strings.Split(rv, ",") {
			cand := strings.TrimSpace(part)
			if cand == "" {
				continue
			}
			if ip, lit, ok := NormalizeURIHostIP(cand); ok {
				if ip != nil {
					add(&ips, lit)
				} else if isAddrRecord {
					malformed = true
				}
			}
		}
	}
	add(&urls, item.URL)
	if item.URL != "" {
		ud, ui, um := extractURLHostCandidates(item.URL)
		domains = append(domains, ud...)
		ips = append(ips, ui...)
		if um {
			malformed = true
		}
	}
	return domains, ips, urls, malformed
}

// extractURLHostCandidates extracts normalized domain and IP host candidates
// from rawURL. Shared by AssetGateCandidates and Asset.interceptCandidates so
// admission and post-insert re-check cannot drift (F402 / B-03).
//
// Invariant: on a clean URL that url.Parse accepts and whose authority contains
// neither '%' nor '\', fallback authority extraction does NOT run, preserving
// the len==1 candidate count pinned by F160/R113 tests.
func extractURLHostCandidates(rawURL string) (domains, ips []string, malformed bool) {
	seenDom := make(map[string]bool, 2)
	seenIP := make(map[string]bool, 2)
	addDom := func(s string) {
		if s = strings.TrimSpace(s); s != "" && !seenDom[s] {
			seenDom[s] = true
			domains = append(domains, s)
		}
	}
	addIP := func(s string) {
		if s = strings.TrimSpace(s); s != "" && !seenIP[s] {
			seenIP[s] = true
			ips = append(ips, s)
		}
	}
	classifyHost := func(host string) {
		if ip, lit, ok := NormalizeURIHostIP(host); ok {
			if ip != nil {
				addIP(lit)
			} else {
				malformed = true
			}
			return
		}
		if h := strings.ToLower(strings.TrimSpace(host)); h != "" {
			addDom(h)
			if c := gateIDNAASCII(h); c != h {
				addDom(c)
			}
			for _, c := range gateHostFormCandidates(h) {
				addDom(c)
				for _, ipLit := range assetDomainIPCandidates(c) {
					addIP(ipLit)
				}
			}
		}
	}

	u, parseErr := url.Parse(rawURL)
	if parseErr == nil {
		if h := u.Hostname(); h != "" {
			classifyHost(h)
		}
	}
	rawAuthRFC := urlAuthorityRaw(rawURL, "/?#")
	if parseErr != nil || strings.ContainsAny(rawAuthRFC, "%\\") {
		ed, ei, em := gateURLFallbackHostCandidates(rawURL, parseErr != nil)
		for _, d := range ed {
			addDom(d)
		}
		for _, ip := range ei {
			addIP(ip)
		}
		if em {
			malformed = true
		}
	}
	return domains, ips, malformed
}

// urlAuthorityRaw extracts the raw authority slice (before userinfo stripping)
// bounded by any character in delims.
func urlAuthorityRaw(raw, delims string) string {
	s := strings.TrimSpace(raw)
	if i := strings.Index(s, "://"); i >= 0 {
		s = s[i+3:]
	}
	if j := strings.IndexAny(s, delims); j >= 0 {
		s = s[:j]
	}
	return s
}

// urlAuthority 从 URL 原文里取出 authority（= host[:port]，已剥 userinfo），取不到返回 ""。
//
// F402 (B-03): 边界分隔符包含 '\\'（WHATWG / curl / 浏览器均将反斜杠视作 authority 终结符），
// 防止 http://127.0.0.1\admin 或 http://%31%32%37.0.0.1\foo 逃逸主分类。
func urlAuthority(raw string) string {
	s := urlAuthorityRaw(raw, "/?#\\")
	if j := strings.LastIndexByte(s, '@'); j >= 0 {
		s = s[j+1:]
	}
	return s
}

func hasASCIIControlByte(s string) bool {
	for i := 0; i < len(s); i++ {
		if s[i] < 0x20 || s[i] == 0x7f {
			return true
		}
	}
	return false
}

func stripASCIIControlBytes(s string) string {
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); i++ {
		if s[i] >= 0x20 && s[i] != 0x7f {
			b.WriteByte(s[i])
		}
	}
	return b.String()
}

// splitURLAuthorityHost 从 authority 取出 host（丢掉 port），ok=false 表示无法判定。
//
// 一个冒号 = host:port，切在冒号处；多个冒号 = 无方括号的 IPv6 字面量（host 里 IPv6 必须
// 带方括号，这是畸形写法），整串当 host 判定更保守 —— `http://::1/` 与
// `http://fe80::1/` 因此仍能落到地址判定上，而不是被切成空 host 后漏掉。
// 方括号形式按 ']' 切；未闭合的括号无法判定，交调用方按畸形处理。
func splitURLAuthorityHost(authority string) (string, bool) {
	a := strings.TrimSpace(authority)
	if a == "" {
		return "", false
	}
	if a[0] == '[' {
		end := strings.IndexByte(a, ']')
		if end < 0 {
			return "", false
		}
		return a[1:end], true
	}
	first := strings.IndexByte(a, ':')
	if first < 0 {
		return a, true
	}
	if first == strings.LastIndexByte(a, ':') {
		return a[:first], true
	}
	return a, true
}

// hexNibble 把一个十六进制字符转成 0..15，非法返回 false。
func hexNibble(c byte) (byte, bool) {
	switch {
	case c >= '0' && c <= '9':
		return c - '0', true
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10, true
	case c >= 'A' && c <= 'F':
		return c - 'A' + 10, true
	}
	return 0, false
}

// decodePercentEscapes 对 host 里的 %XX 做【一次】解码；含畸形的 '%' 序列时 ok=false。
//
// 为什么只解一次、而不是循环解到不动点：客户端在解析 URL 时也只解一次。实测
// `curl http://%2531%2532%2537.0.0.1:1/` → "URL rejected: Bad hostname"（解一次得到
// 字面量 `%31%32%37.0.0.1`，无法解析即拒绝），只有 `http://%31%32%37.0.0.1/` 才连
// 127.0.0.1。循环解码会把 `%2531...` 判成 127.0.0.1 —— 那是一个真实客户端【连不上】的
// 串，等于把不可达写法当成回环来误杀；一次解码与客户端行为逐字对齐。
func decodePercentEscapes(s string) (string, bool) {
	if !strings.Contains(s, "%") {
		return s, true
	}
	var b strings.Builder
	b.Grow(len(s))
	for i := 0; i < len(s); {
		if s[i] != '%' {
			b.WriteByte(s[i])
			i++
			continue
		}
		if i+2 >= len(s) {
			return "", false
		}
		hi, ok1 := hexNibble(s[i+1])
		lo, ok2 := hexNibble(s[i+2])
		if !ok1 || !ok2 {
			return "", false
		}
		b.WriteByte(hi<<4 | lo)
		i += 3
	}
	return b.String(), true
}

// gateURLExtraHostCandidates 返回 URL 的 authority 在【百分号解码后】新增的分类候选。
//
// 只对「解码后与原文不同」的 host 产出候选：解码不变时上面 url.Parse 那条既有路径已经
// 覆盖，重复追加会改变 ips/domains 的元素个数（既有用例断言 len==1），而闸门只需要
// 「命中即可」，候选越少越不容易被别的断言/日志依赖。
// 与 URL host 的既有分类逐字同源：规范 IP 字面量 → ips；可解析名字 → domains（小写）；
// 自称 IP 却解析失败 → malformed=true，由调用方整条拒绝（与 F84 契约一致）。
func gateURLExtraHostCandidates(rawURL string) (domains, ips []string, malformed bool) {
	return gateURLFallbackHostCandidates(rawURL, false)
}

// gateURLFallbackHostCandidates performs manual authority extraction and
// single-pass percent decoding when url.Parse failed OR authority contains '%'
// or '\' (F402 / B-03).
func gateURLFallbackHostCandidates(rawURL string, parseFailed bool) (domains, ips []string, malformed bool) {
	rawAuthRFC := urlAuthorityRaw(rawURL, "/?#")
	hasBackslash := strings.Contains(rawAuthRFC, "\\")
	if hasBackslash {
		// Backslash inside authority is invalid per RFC 3986 and creates
		// WHATWG-vs-RFC3986 host confusion; fail closed on write while still
		// extracting host candidates for post-insert review.
		malformed = true
	}

	var authorities []string
	authSlash := urlAuthority(rawURL)
	if authSlash != "" {
		authorities = append(authorities, authSlash)
	}
	if hasBackslash {
		// If RFC-3986 userinfo splitting (after last '@') yields a second clean
		// host candidate (e.g. http://evil.com\@127.0.0.1/), evaluate it too.
		if j := strings.LastIndexByte(rawAuthRFC, '@'); j >= 0 {
			rfcHostPart := strings.TrimSpace(rawAuthRFC[j+1:])
			if rfcHostPart != "" && !strings.Contains(rfcHostPart, "\\") && rfcHostPart != authSlash {
				authorities = append(authorities, rfcHostPart)
			}
		}
	}
	if len(authorities) == 0 {
		if parseFailed {
			return nil, nil, true
		}
		return nil, nil, malformed
	}

	for _, authority := range authorities {
		if !parseFailed && !hasBackslash && !strings.Contains(authority, "%") {
			continue
		}
		rawHost, ok := splitURLAuthorityHost(authority)
		if !ok {
			malformed = true
			continue
		}
		if hasASCIIControlByte(rawHost) {
			malformed = true
			rawHost = stripASCIIControlBytes(rawHost)
		}
		rawHost = strings.TrimSpace(rawHost)
		if rawHost == "" {
			if parseFailed {
				malformed = true
			}
			continue
		}
		host, ok := decodePercentEscapes(rawHost)
		if !ok {
			malformed = true
			continue
		}
		if hasASCIIControlByte(host) {
			malformed = true
			host = stripASCIIControlBytes(host)
		}
		host = strings.TrimSpace(host)
		if host == "" {
			if parseFailed {
				malformed = true
			}
			continue
		}
		if !parseFailed && !hasBackslash && host == rawHost {
			continue
		}
		if ip, lit, ok := NormalizeURIHostIP(host); ok {
			if ip == nil {
				malformed = true
				continue
			}
			ips = append(ips, lit)
			continue
		}
		if h := strings.ToLower(host); h != "" {
			domains = append(domains, h)
			if c := gateIDNAASCII(h); c != h {
				domains = append(domains, c)
			}
			for _, c := range gateHostFormCandidates(h) {
				domains = append(domains, c)
				if ip, lit, ok := NormalizeURIHostIP(c); ok && ip != nil {
					ips = append(ips, lit)
				}
			}
		}
	}
	return domains, ips, malformed
}

// gateIDNAASCII 把 host 做一次 IDNA ASCII 化，与 net/http 自己做的【同一件事】。
//
// 为什么闸门必须做：ARTEX 的所有出站 HTTP 走 net/http，而它把 host 交给解析器之前会
// 先跑 canonicalAddr → idnaASCII → `idna.Lookup.ToASCII`（GOROOT/src/net/http/
// transport.go:3196 与 request.go:791）。于是「写入闸门看到的串」与「客户端真正连的
// 主机」可以是两个不同的字符串：实测 `１２７.０.０.１`（U+FF11 全角数字）、
// `127。0。0。1`（U+3002 表意句号）、`127．0．0．1`（U+FF0E 全角句号）都被
// idna.Lookup 映射成 ASCII 的 `127.0.0.1`，local\u200bhost / ⅼocalhost(U+217C) /
// ⓛocalhost(U+24DB) 被映射成 `localhost`，localhost。(U+3002) 映射成 `localhost.`。
// 这些串在闸门里既不是 IP 也不是 localhost ⇒ 放行；客户端侧却连到回环。
// 用本地 listener 实测确认过：dialer 收到的 addr 已被改写成 127.0.0.1:PORT /
// localhost:PORT，连接落在 127.0.0.1 上（见 zz_f165_gate_gaps_test.go 的表格）。
//
// 为什么这是【规范化】而不是枚举：等价写法由 UTS#46 映射表定义（全角、兼容字符、
// 零宽字符、大小写折叠……），穷举补不全 —— 与 F160 尾点、R89 的教训同一条。
// 直接复用客户端用的那个 profile，是唯一能保证两侧永远一致的做法。
//
// 刻意的边界（防误杀）：
//   - 纯 ASCII 输入原样返回，不调用 idna（与 net/http 的 `ascii.Is` 快路径一致），
//     因此 256.0.0.1 / 0x0x1 / dead.beef / 所有 IPv6 与 zone id 判定完全不变；
//   - idna 报错时回落到原串，不拒绝、不改写（与 net/http 的 err != nil 分支一致）。
//     实测 `例子.测试` 正常映射成 xn--fsqu00a.xn--0zwm56d；而阿拉伯-印度数字
//     `١٢٧.0.0.1`、带 `%` 的 zone id、IPv6 冒号等 idna 拒绝的写法原样返回。
func gateIDNAASCII(host string) string {
	for i := 0; i < len(host); i++ {
		if host[i] < 0x80 {
			continue
		}
		if a, err := idna.Lookup.ToASCII(host); err == nil {
			return a
		}
		return host
	}
	return host
}

// gateResolverIDNAASCII 返回「客户端 IDNA 之外、本机解析器仍会应用」的那一层映射。
//
// 为什么需要第二层（R123 实测）：gateIDNAASCII 复用的是 net/http 用的 `idna.Lookup`
// profile，而该 profile 是 **nontransitional**（idna.go:274 `transitionalLookup = false`）。
// UTS#46 的 deviation 字符（U+200C ZWNJ / U+200D ZWJ）在 nontransitional 下**保留**，
// 于是 `local\u200dhost` 被 idna.Lookup 判成 invalid label（报错）→ net/http 按自己的
// 分支把**原串**交给解析器；而解析器（本机实测）对同一个名字仍套用 **transitional**
// 映射，把 ZWJ 丢掉，得到 `localhost` ⇒ 真的连到 127.0.0.1。
// 实测（本地 127.0.0.1 listener 的 accept 作唯一判据，R89 口径）：
//
//	local\u200dhost → accept 3/3 ｜ local\u200chost → accept 3/3 ｜ local\u200bhost(ZWSP) → accept（F165 已修）
//	local\u00a0host(NBSP) → 0/3 ｜ local\u3000host → 0/3 ｜ local\u202ehost → 0/3（不可达，保持放行）
//
// 即「哪一层丢掉字符」不是 U+200B 独有，而是 deviation 字符整类。F165 只按
// `idna.Lookup` 成功/失败看，恰好覆盖了 ZWSP（它不属 deviation，transitional 与
// nontransitional 都映射成空），漏掉了 ZWJ/ZWNJ 这一对。
//
// 为什么是「再加一层候选」而不是改 gateIDNAASCII：gateIDNAASCII 的契约是
// **与 net/http 逐字一致**（纯 ASCII 不改写、报错回落原串），它被 F165 的用例钉住；
// 往里塞第二层会让「客户端看到什么」与「闸门看到什么」再次混为一谈。这里按 F160 的
// 分层：客户端那层保持原样（候选照旧保留原文），解析器那层作为**追加候选**参与判定。
//
// 返回值语义："": 无需追加（客户端那层已成功映射，或两层都拒绝、或映射后与原串相同）。
// 只对非 ASCII 输入工作，且只在客户端 profile **失败**时才问第二层 —— 因此
// 256.0.0.1 / 0x0x1 / 全部 IPv6 / zone id / 纯 ASCII 域名行为一个都不变。
func gateResolverIDNAASCII(host string) string {
	ascii := true
	for i := 0; i < len(host); i++ {
		if host[i] >= 0x80 {
			ascii = false
			break
		}
	}
	if ascii {
		return ""
	}
	// 客户端 profile 成功 ⇒ 客户端与闸门已经看到同一个名字，第二层无用武之地。
	// （不能在这里「顺便」改用 transitional 的结果：那会连带改变 ß/ς 等合法 IDN 的
	// 判定，属于超范围的行为变更。）
	if _, err := idna.Lookup.ToASCII(host); err == nil {
		return ""
	}
	out, err := idna.New(idna.MapForLookup(), idna.Transitional(true)).ToASCII(host)
	if err != nil {
		return ""
	}
	out = strings.TrimSpace(out)
	if out == "" || out == host {
		return ""
	}
	return out
}

// gateHostFormCandidates 返回一个 host 需要【追加】的规范候选：客户端视角
// （gateIDNAASCII）与解析器视角（gateResolverIDNAASCII）各一份，去重且不产生空串。
//
// 为什么两层的候选都要留在候选集里而不是取其一：F160 的分层结论 —— 客户端那层的
// 结果决定「客户端会连谁」，解析器那层的结果决定「名字会被解析成谁」，闸门要同时看见
// 两者才不会有缝。原文永远保留（域名规则语义不变），这里只追加。
func gateHostFormCandidates(host string) []string {
	var out []string
	seen := map[string]bool{host: true}
	for _, c := range []string{gateIDNAASCII(host), gateResolverIDNAASCII(host)} {
		if c != "" && !seen[c] {
			seen[c] = true
			out = append(out, c)
		}
	}
	return out
}

// canonicalGateHost 返回用于【域名全等判定】的规范形式：先做客户端同款 IDNA 映射，
// 再剥掉一个尾点（根域分隔符）。
//
// 为什么必须剥：DNS 的绝对名（FQDN）尾点只是根域标记，语义与不带尾点完全相同 ——
// 实测 net.LookupHost("localhost.") 与 LookupHost("localhost") 都返回 [127.0.0.1 ::1]，
// curl `http://localhost./` 也真的连回环。而内置的 exact_domain localhost 此前是裸
// EqualFold，"localhost." ≠ "localhost" ⇒ 三个字符绕过闸门（R108 缺口 1/5）。
//
// 只剥【一个】尾点：`localhost..` 不是合法名字（客户端也解析不到），保持不命中，
// 不为它新开通道。大小写交给 EqualFold（DNS 名大小写不敏感）。域名侧不做其它改写 ——
// exact 语义必须保持精确，`mylocalhost.com` 这类含子串的正常域名不得被卷进来。
// 长度判定用 >1，使单独的 "." 保持原样而不是变成空串。
func canonicalGateHost(s string) string {
	s = gateIDNAASCII(strings.TrimSpace(s))
	// R123：客户端那层拒绝时，解析器仍会套用 transitional 映射（见
	// gateResolverIDNAASCII）。这里必须在【同一处】补上，否则 `local\u200dhost`
	// 这类名字在闸门里既不是 localhost 也不是 IP，而客户端实测连到 127.0.0.1。
	// gateResolverIDNAASCII 自身保证：纯 ASCII 与「客户端已成功映射」两种情形都返回
	// ""（不改写），因此既有判定一字不变。
	if r := gateResolverIDNAASCII(s); r != "" {
		s = r
	}
	if len(s) > 1 && strings.HasSuffix(s, ".") {
		s = s[:len(s)-1]
	}
	return s
}

// gateHostEqual 判断候选域名与规则 pattern 是否是【同一个名字】（大小写不敏感、
// 尾点等价）。见 canonicalGateHost 的说明。
func gateHostEqual(candidate, pattern string) bool {
	return strings.EqualFold(canonicalGateHost(candidate), canonicalGateHost(pattern))
}

// AssetGateRules 装载一次写入操作要用的完整规则集：
//
//	block = 全局 asset_intercept_rules（含内置 .gov/.edu 黑名单） ∪ 任务级 block
//	allow = 任务级 allow（白名单；taskID<=0 时为空，即不启用白名单）
//
// 任何一步读取失败都返回错误，由调用方拒绝写入（fail-closed）：
// 绝不能把「读不到规则」当成「没有规则」，否则 DB 抖动/超时/权限错误会让
// 全局内置黑名单与任务级白名单一起静默失效，而写入照常发生。
func (s *AssetStore) AssetGateRules(taskID int64) (block, allow []AssetInterceptRule, err error) {
	if s == nil || s.db == nil {
		return nil, nil, fmt.Errorf("资产库未初始化，无法读取资产拦截规则")
	}
	if s.tx != nil {
		return assetGateRulesWithQuerier(s.tx, taskID)
	}
	block, err = s.db.ListAssetInterceptRules()
	if err != nil {
		return nil, nil, err
	}
	if taskID > 0 {
		tb, ta, err := s.TaskInterceptRulesSplit(taskID)
		if err != nil {
			return nil, nil, err
		}
		block = append(block, tb...)
		allow = ta
	}
	return block, allow, nil
}

type sqlQueryRunner interface {
	Query(query string, args ...any) (*sql.Rows, error)
}

func assetGateRulesWithQuerier(q sqlQueryRunner, taskID int64) (block, allow []AssetInterceptRule, err error) {
	rows, err := q.Query(`SELECT ` + assetInterceptRuleCols + ` FROM asset_intercept_rules ORDER BY builtin DESC, id DESC`)
	if err != nil {
		return nil, nil, err
	}
	defer rows.Close()
	for rows.Next() {
		r, err := scanAssetInterceptRule(rows)
		if err != nil {
			return nil, nil, err
		}
		block = append(block, r)
	}
	if err := rows.Err(); err != nil {
		return nil, nil, err
	}
	if taskID <= 0 {
		return block, nil, nil
	}
	trows, err := q.Query(`SELECT `+taskInterceptRuleCols+` FROM task_intercept_rules WHERE task_id=$1 ORDER BY action, id`, taskID)
	if err != nil {
		return nil, nil, err
	}
	defer trows.Close()
	for trows.Next() {
		r, err := scanTaskInterceptRule(trows)
		if err != nil {
			return nil, nil, err
		}
		if r.Action == "allow" {
			allow = append(allow, r)
		} else {
			block = append(block, r)
		}
	}
	if err := trows.Err(); err != nil {
		return nil, nil, err
	}
	return block, allow, nil
}

// hasEnabledIPAllowRule reports whether allowRules contains at least one
// enabled IP/CIDR-based allow rule.
func hasEnabledIPAllowRule(rules []AssetInterceptRule) bool {
	for _, r := range rules {
		if !r.Enabled {
			continue
		}
		switch r.Kind {
		case "exact_ip", "fuzzy_ip", "cidr":
			return true
		}
	}
	return false
}

// assetGateAllowCandidates returns only the primary target candidates eligible
// to satisfy task allowlist rules (action='allow'), preventing cross-field
// allowlist smuggling (F402 / B-16): e.g. passing decorative Domain alongside
// an out-of-scope URL, or BoundDomains alongside an out-of-scope IP.
func assetGateAllowCandidates(item AssetGateInput) (domains, ips, urls []string) {
	var primary AssetGateInput
	typ := strings.ToLower(strings.TrimSpace(item.Type))
	switch typ {
	case "ip":
		primary = AssetGateInput{IP: item.IP}
		if strings.TrimSpace(primary.IP) == "" {
			primary.ServiceIP = item.ServiceIP
		}
	case "root_domain", "subdomain":
		primary = AssetGateInput{Domain: item.Domain}
	case "endpoint":
		primary = AssetGateInput{URL: item.URL}
	case "service":
		if strings.TrimSpace(item.URL) != "" {
			primary = AssetGateInput{URL: item.URL}
		} else {
			primary = AssetGateInput{Domain: item.Domain, IP: item.IP, ServiceIP: item.ServiceIP}
		}
	default:
		// Callers that have not set Type:
		// - If URL is present, the asset is an HTTP service/endpoint whose
		//   primary identity is strictly URL (+ its host).
		// - Otherwise, never allow decorative BoundDomains to satisfy allowRules.
		if strings.TrimSpace(item.URL) != "" {
			primary = AssetGateInput{URL: item.URL}
		} else {
			primary = AssetGateInput{Domain: item.Domain, IP: item.IP, ServiceIP: item.ServiceIP}
		}
	}
	domains, ips, urls, _ = AssetGateCandidates(primary)
	return domains, ips, urls
}

// EvaluateAssetGateInputs 对一组待落库资产输入项逐个执行闸门判定，返回第一个被拒项的
// 判定结果与其下标（全部通过时下标为 -1）。
// 候选串提取与判定都走本文件的共享实现，保证「服务端录入」与「agent 插入」判定一致。
//
// 先看 malformed：畸形 host（256.0.0.1 / 1.2.3.4.5）无法安全归类，NormalizeURIHostIP
// 的契约要求调用方整条拒绝，而不是丢掉那个 host 后继续用其余字段判定。此前只丢弃候选，
// 于是同一项里的 url / domain 仍照常参与匹配，一条本该被拒的输入可能被放行。
//
// F402 (B-16): block 规则检查全部字段候选，allow 白名单只接受该资产类型的主目标字段
// （防止用装饰性 domain / bound_domains 绕过任务白名单夹带越界 URL 或 IP）。
func EvaluateAssetGateInputs(blockRules, allowRules []AssetInterceptRule, items []AssetGateInput) (AssetGateDecision, int) {
	checkAllow := hasEnabledRule(allowRules)
	for i := range items {
		domains, ips, urls, malformed := AssetGateCandidates(items[i])
		if malformed {
			return AssetGateDecision{Allowed: false, Reason: MalformedAssetTargetReason}, i
		}
		if rule, _, ok := MatchAssetInterceptRules(blockRules, domains, ips, urls); ok {
			return AssetGateDecision{Allowed: false, Reason: rule.Reason()}, i
		}
		if checkAllow {
			ad, ai, au := assetGateAllowCandidates(items[i])
			if _, _, ok := MatchAssetInterceptRulesMode(allowRules, ad, ai, au, interceptMatchAllow); !ok {
				return AssetGateDecision{Allowed: false, Reason: "不在任务允许(白名单)范围内，不允许测试"}, i
			}
		}
	}
	return AssetGateDecision{Allowed: true}, -1
}

// MalformedAssetTargetReason 是「目标写法无法安全解析」的拒绝原因。它刻意不提具体
// 字段值（Reason 的契约是不含资产标识），由调用方附上下标/标签。
const MalformedAssetTargetReason = "目标地址写法非法（疑似 IP 但无法解析，如 256.0.0.1 / 1.2.3.4.5），不允许写入资产库"

// NormalizeURIHostIP 把 URL host 归一化成 net.IP 与规范 IP 字面量。
//
// 为什么不能用 net.ParseIP 直接判：它只认标准 IPv4/IPv6 字面量，而 inet_aton
// 系的整数写法（http://2130706433/、http://0x7f.0.0.1/、http://0177.0.0.1/、
// http://127.1/ 等）在浏览器/curl 里同样指向 127.0.0.1。此前这类 host 被归进
// domains，于是 cidr / exact_ip / fuzzy_ip 这些基于规范 IP 的拦截规则全部匹配
// 不到，形成回环/内网地址的拦截绕过(OCR 缺陷 6)。
//
// 返回契约：(non-nil ip, ip.String(), true) 表示「host 确实是 IP 字面量」；
// ("", "", false) 表示「按域名处理」；("", host, true) 表示「畸形/越界写法，
// 不能安全当域名放行」——调用方应整条拒绝而不是降级成域名匹配。
func NormalizeURIHostIP(host string) (net.IP, string, bool) {
	// F165：先按客户端同款 IDNA 映射再判。net/http 在把 host 交给解析器前会跑
	// idna.Lookup.ToASCII（见 gateIDNAASCII），于是 `１２７.０.０.１` 这类非 ASCII
	// 写法在客户端侧已变成 127.0.0.1，而闸门的 net.ParseIP/宽松解析只看原串 ⇒
	// 被判成普通域名放行。映射一次即可让两侧看到同一个 host。
	// 边界：纯 ASCII 原样返回，idna 报错回落原串 —— 既有 IP/IPv6/zone/畸形判定
	// 一个都不改（256.0.0.1、::1、fe80::1%eth0、0x0x1 的行为与 F160 完全一致）。
	h := strings.TrimSpace(gateIDNAASCII(host))
	// R123：客户端 profile 拒绝（deviation 字符 U+200C/U+200D）时，解析器仍按
	// transitional 映射把字符丢掉 —— 见 gateResolverIDNAASCII 的实测表。不补这一层，
	// `local\u200dhost` 会被当成普通域名放行，而客户端连到回环。
	if r := gateResolverIDNAASCII(h); r != "" {
		h = r
	}
	if h == "" {
		return nil, "", false
	}
	// url.Hostname() 已去掉 IPv6 方括号；此处再兜一层，兼容直接传入 "[::1]" 的调用方。
	if len(h) >= 2 && h[0] == '[' && h[len(h)-1] == ']' {
		h = h[1 : len(h)-1]
	}
	// 尾点(根域名点)：curl/部分解析器把 "127.0.0.1." 解析成 127.0.0.1，而 glibc
	// inet_aton 与 Go 的 net.ParseIP 都拒绝它 —— 于是它被当成普通域名放行，
	// cidr/exact_ip 规则全部落空，残留 SSRF(OCR 缺陷 6 同类变体)。
	// 只剥离一个尾点，且剥离后仍走下面的 IP 判定：判定失败就按域名处理，所以正常的
	// DNS 绝对名写法 "example.com."(FQDN) 不会被误判成 IP，也不会被误拒。
	if len(h) > 1 && strings.HasSuffix(h, ".") {
		h = h[:len(h)-1]
	}
	// 方括号 IPv6 的 zone id（RFC 6874）：`http://[fe80::1%25eth0]/` 经 url.Parse 后
	// Hostname() 是 `fe80::1%eth0`。zone id 只指定【走哪个网卡】，不改变地址本身，
	// 而 net.ParseIP 对带 zone 的串返回 nil ⇒ fe80::1%eth0 会被当成普通域名放行，
	// 与不带 zone 的 fe80::1 判定不一致（同一地址、两种结论）。这里把 zone 剥掉再判，
	// 让两者落到同一个地址判定上。未指定/畸形形态（`%` 后为空）不剥，保持不命中。
	if i := strings.IndexByte(h, '%'); i > 0 && i < len(h)-1 {
		h = h[:i]
	}
	// 标准字面量(含 IPv6、IPv4-mapped)走原路径，行为不变；唯一的例外是
	// v4-compatible IPv6（::7f00:1 / ::127.0.0.1），必须先归一化成 IPv4，
	// 否则 to4()==nil、String() 不出 IPv4 → cidr/exact_ip 规则落空。
	if ip := net.ParseIP(h); ip != nil {
		if v4, lit, ok := v4CompatibleAsIPv4(ip); ok {
			return v4, lit, true
		}
		return ip, ip.String(), true
	}
	// 只把「看起来就是 IPv4 整数/混合进制写法」的 host 送进宽松解析，
	// 避免影响普通域名(如 localhost、例子.测试)的既有分类。
	if !looksLikeLegacyIPv4(h) {
		return nil, "", false
	}
	if ip, ok := parseLegacyIPv4(h); ok {
		return ip, ip.String(), true
	}
	// 疑似 IP 却解析失败(位数越界/空段等)：不放行、不降级成域名。
	return nil, h, true
}

// v4CompatibleAsIPv4 识别 IPv4-compatible IPv6 字面量（::a.b.c.d 与 ::xxxx:yyyy，
// 即前 12 字节全 0）并归一化成对应的 IPv4。
//
// 为什么要单独处理：net.ParseIP 认这类字面量，但 to4()==nil 且 String() 输出 IPv6
// 写法，于是 net.IPNet.Contains 永远落空 —— 而 Linux 上 IPV6_V6ONLY=0 时
// V4MAPPED 并不覆盖 v4-compatible，connect() 仍会打到 127.0.0.1。即
// http://[::7f00:1]/ 可以真的连上回环，却绕过所有基于规范 IP 的拦截规则。
//
// 排除项（避免误伤合法 IPv6）：全零地址 ::（未指定地址）与 ::1（回环，IPv6 自身
// 语义，String() 已是规范写法，无需归一化）。IPv4-mapped(::ffff:a.b.c.d) 不在
// 此列：它的 to4() 已非 nil，走标准路径即可。
func v4CompatibleAsIPv4(ip net.IP) (net.IP, string, bool) {
	if ip == nil || ip.To4() != nil {
		return nil, "", false
	}
	b := ip.To16()
	if b == nil {
		return nil, "", false
	}
	for i := 0; i < 12; i++ {
		if b[i] != 0 {
			return nil, "", false
		}
	}
	if b[12] == 0 && b[13] == 0 && b[14] == 0 && b[15] == 0 {
		return nil, "", false // :: 未指定地址
	}
	if b[12] == 0 && b[13] == 0 && b[14] == 0 && b[15] == 1 {
		return nil, "", false // ::1 回环，保持 IPv6 语义
	}
	v4 := net.IPv4(b[12], b[13], b[14], b[15])
	return v4, v4.String(), true
}

// assetDomainIPCandidates 尝试把一个 domain 原文（待落库输入项 / 已落库资产的
// domain 列）当成 IP 字面量归一化，返回其规范 IP 候选串。
// 为什么需要：URL host 的归一化只作用于「写入判定/复核时取出 URL host」这条路径，
// 对 legacy 行（种子/同步早期写下的 domain='0x7f.0.0.1' 之类，或 ip 列留空而 domain
// 存了变体写法）无效 —— 匹配阶段直接比较 assets.domain 原文，cidr / exact_ip 规则
// 仍然落空。这里在匹配时补一次归一化尝试，把这类行按其规范 IP 参与 cidr/exact_ip 匹配。
//
// 语义边界（刻意保守，避免误伤域名）：
//   - 返回空切片 = 「它不是 IP 字面量」或「畸形写法」→ 调用方保持原有域名原文匹配，
//     不做任何降级；畸形写法(=="ok 但 ip==nil"，如 256.0.0.1 / 0x0x1)只作为域名规则
//     的候选，绝不当成 IP 参与 cidr/exact_ip 判定，否则又开一条新绕过通道；
//   - 单标签纯数字(如 "1" / "42")本函数【照常】归一化（inet_aton 语义下它就是 IP，
//     "2130706433" 正是最典型的回环绕过写法，不能豁免）。调用方 AssetGateCandidates /
//     Asset.interceptCandidates 现在都直接接受这个结果 —— F53 之前这里曾是分歧点
//     （调用方刻意跳过单标签数字），R29 实测证明那是一条真实的回环绕过通道。
func assetDomainIPCandidates(domain string) []string {
	d := strings.TrimSpace(domain)
	if d == "" {
		return nil
	}
	ip, lit, ok := NormalizeURIHostIP(d)
	if !ok || ip == nil {
		return nil
	}
	return []string{lit}
}

// isMalformedIPLiteral 判断一个 domain / ip / service_ip 原文是否是
// 「疑似 IP 但无法解析」的畸形写法（256.0.0.1 / 1.2.3.4.5 / 0x0x1 /
// 99999999999999999999999），即 NormalizeURIHostIP 的 `ok 但 ip==nil` 分支。
//
// 为什么要单独抽出来：R55 §2.3 实测这三条通道此前只有 URL host 会置 malformed，
// domain / ip / service_ip 走的是 add()/assetDomainIPCandidates()，畸形写法被静默
// 丢弃候选后**闸门放行** —— CIDR / 精确 IP 规则对它们完全不生效。
//
// 误伤边界（关键）：判据来自 NormalizeURIHostIP 自身，而不是「长数字串」之类的
// 启发式，所以正常域名（example.com / sub.example.com / localhost / dead.beef /
// face.book）继续按域名处理、不置 malformed；合法 IP（198.51.100.7 / 0177.0.0.1）
// 照常归一化。只有「外形像 IPv4（全十进制段或 0x 十六进制段）却解析失败」才会命中。
//
// 尾点变体（F160/R108 缺口 1）：只把【一个】尾点交给判定，`256.0.0.1.` 因此与
// `256.0.0.1` 一样被判畸形。这不是新增误杀面 —— 尾点在 DNS 里只是根域标记，
// `256.0.0.1.` 与 `256.0.0.1` 是同一个（同样不可解析的）名字；此前它靠「多一个点
// 就绕过 malformed 判定」溜过闸门，与 `localhost.` 绕过 exact_domain 是同一形状。
// 正常 FQDN（example.com.）剥掉尾点后仍按域名处理，不受影响。
func isMalformedIPLiteral(s string) bool {
	_, _, ok := NormalizeURIHostIP(canonicalGateHost(s))
	if !ok {
		return false // 按域名处理：不是畸形
	}
	ip, _, _ := NormalizeURIHostIP(canonicalGateHost(s))
	return ip == nil
}

// looksLikeLegacyIPv4 判断 host 是否是 IPv4 的十进制/八进制/十六进制写法。
// 逐段严格判定（每段必须是全十进制数字，或 0x/0X + 至少一位十六进制数字），
// 这样 "dead.beef" / "face.book" 这类合法域名不会被误判成 IP 而被拒。
// 段数 >4 或每段越界仍算「疑似 IP」——让 parseLegacyIPv4 失败后走拒绝分支，
// 而不是降级成域名匹配。
func looksLikeLegacyIPv4(h string) bool {
	for _, p := range strings.Split(h, ".") {
		if !legacyIPv4PartShape(p) {
			return false
		}
	}
	return true
}

// legacyIPv4PartShape 判断单段是否符合「十进制全数字」或「0x+十六进制」外形。
func legacyIPv4PartShape(p string) bool {
	if p == "" {
		return false
	}
	if len(p) > 2 && p[0] == '0' && (p[1] == 'x' || p[1] == 'X') {
		for i := 2; i < len(p); i++ {
			if !isHexDigit(p[i]) {
				return false
			}
		}
		return true
	}
	for i := 0; i < len(p); i++ {
		if p[i] < '0' || p[i] > '9' {
			return false
		}
	}
	return true
}

func isHexDigit(c byte) bool {
	return (c >= '0' && c <= '9') || (c >= 'a' && c <= 'f') || (c >= 'A' && c <= 'F')
}

// parseLegacyIPv4 按 inet_aton 语义解析 IPv4：支持 1~4 段、每段十进制/八进制
// (前导 0)/十六进制(0x)混合；段数不足 4 时最后一段吃掉剩余字节(127.1 → 127.0.0.1，
// 单段则吃满 32 位)。段数、段值或位数越界即失败——失败必须视为拒绝，
// 否则畸形写法还能绕过拦截。
func parseLegacyIPv4(h string) (net.IP, bool) {
	parts := strings.Split(h, ".")
	if len(parts) == 0 || len(parts) > 4 {
		return nil, false
	}
	var v uint64
	for i, p := range parts {
		n, ok := parseLegacyIPv4Part(p)
		if !ok {
			return nil, false
		}
		// 最后一段吃掉剩余字节：1 段→32 位，2 段→24 位，3 段→16 位，4 段→8 位。
		if i == len(parts)-1 && len(parts) < 4 {
			bits := uint(8 * (5 - len(parts)))
			if n >= uint64(1)<<bits {
				return nil, false
			}
			v = v<<bits | n
			break
		}
		if n > 255 {
			return nil, false
		}
		v = v<<8 | n
	}
	return net.IPv4(byte(v>>24), byte(v>>16), byte(v>>8), byte(v)), true
}

// parseLegacyIPv4Part 解析单个 IPv4 段：0x/0X 前缀按十六进制，前导 0 按八进制，
// 其余按十进制。空段、多余前缀(0x0x1)或含非法字符即失败。
func parseLegacyIPv4Part(p string) (uint64, bool) {
	if p == "" {
		return 0, false
	}
	base := 10
	s := p
	if len(p) > 2 && p[0] == '0' && (p[1] == 'x' || p[1] == 'X') {
		base, s = 16, p[2:]
	} else if len(p) > 1 && p[0] == '0' {
		base = 8
	}
	n, err := strconv.ParseUint(s, base, 32)
	if err != nil {
		return 0, false
	}
	return n, true
}
