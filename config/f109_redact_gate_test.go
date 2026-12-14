package config

import (
	"regexp"
	"strings"
	"testing"
	"unicode"
)

// [F109] 盯住「脱敏剩余 94% 代价」的修复：F102 用 3,005 行真实生产 `=` 行实测，
// F101 的 redactKeywordMayMatch 只挡住其中 ~6.4%；其余代价来自 redactHeaderText /
// redactJSONKVText —— 它们此前唯一的「廉价判据」是分隔符（`:` / `{` / `"`），
// 而普通日志行几乎都含 `:`，于是每行都要跑两遍正则（实测 21.4 µs / 51.0 µs）。
//
// 修法与 F101 同构：给这两条路径各加一个**只做字节扫描**的前置判据，判据为假即
// 证明正则不可能改动输入。本文件钉住两件相反的事：
//   - 安全：判据绝不把真实泄漏挡在正则之外（判据必须是每条正则的超集）；
//   - 只做减法：redactText 必须与「无判据」路径逐字节一致。
//
// 设计取舍（实测教训）：曾尝试把三个判据合并成一趟扫描，需要第二份分支表；实测该表
// 漏了 7 个敏感词（accesskey / refreshtoken / idtoken / …），故**放弃合并**，改为
// 每个 pass 自带判据。TestF109TextGateCoversEveryPass 现在逐 pass 验证。
//
// 本文件里的 Core/ Ungated 函数是「修复前行为」的参考基准，只用于差分对照。

// redactHeaderRegexes 是 redactHeaderText 依次运行的三条正则，用于从正则自身的
// 源文本里抽取头名（结构式超集证明）。
var redactHeaderRegexes = []*regexp.Regexp{
	redactHeaderBracketRe, redactHeaderRe, redactCookieHeaderRe,
}

// redactHeaderTextCore 是 redactHeaderText 去掉 [F109] 判据后的正则核心。
func redactHeaderTextCore(s string) string {
	s = redactHeaderBracketRe.ReplaceAllString(s, "[${1}: "+RedactedMask)
	s = redactHeaderRe.ReplaceAllString(s, "${1}${2}"+RedactedMask)
	return redactCookieHeaderRe.ReplaceAllString(s, "${1}${2}"+RedactedMask)
}

// redactJSONKVTextCore 是 redactJSONKVText 去掉 [F109] 判据后的正则核心。
func redactJSONKVTextCore(s string) string {
	return redactJSONKVRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := redactJSONKVRe.FindStringSubmatch(m)
		if len(sub) < 3 || !sensitiveKey(sub[1]) {
			return m
		}
		return `"` + sub[1] + `":"` + RedactedMask + `"`
	})
}

// redactTextPreF109 精确复刻 **F109 之前**的 redactText：F101 的关键字判据已经在位
// （redactKeywordReplaceAll 自带 redactKeywordMayMatch），而 header / JSON 两条路径
// 只有分隔符快路、没有廉价判据。
//
// 注意不要用 redactKeywordReplaceAllUngated 来构造「修复前」基线：那连 F101 一起
// 去掉了，会把本条目的收益虚增一个数量级。
func redactTextPreF109(s string) string {
	if s == "" {
		return s
	}
	if strings.Contains(s, "=") {
		s = redactKeywordReplaceAll(s)
	}
	if strings.ContainsRune(s, ':') {
		s = redactHeaderTextCore(s)
	}
	if strings.Contains(s, "{") || strings.Contains(s, `"`) {
		s = redactJSONKVTextCore(s)
	}
	if strings.Contains(s, "://") {
		s = redactDSNUserinfo(s)
	}
	return s
}

// --- 1. 超集证明（差分式 + 结构式） ------------------------------------------

// TestF109HeaderGateCoversEveryHeaderName 是 header 判据的安全根基：候选头名来自
// 三条正则**自己的源文本**（结构式，不手抄），凡「真正则会改动」的输入，判据必须放行。
// 以后往正则里加头名而忘了同步判据，本测试立刻失败。
func TestF109HeaderGateCoversEveryHeaderName(t *testing.T) {
	candidates := []string{
		"authorization", "proxy-authorization", "authentication",
		"x-api-key", "x-auth-token", "x-amz-security-token", "x-token", "x-key",
		"api-key", "cookie", "set-cookie",
	}
	seen := map[string]bool{}
	for _, re := range redactHeaderRegexes {
		for _, w := range regexp.MustCompile(`[a-z][a-z0-9-]{2,}`).FindAllString(re.String(), -1) {
			if !seen[w] {
				seen[w] = true
				candidates = append(candidates, w)
			}
		}
	}

	checked := 0
	for _, name := range candidates {
		for _, in := range []string{
			name + ": sk-live-1",
			"[" + name + ": sk-live-1",
			"[" + name + ": sk-live-1]",
			"debug " + name + ": sk-live-1",
			"a=1; " + name + ": sk-live-1",
		} {
			if redactHeaderTextCore(in) == in {
				continue // 真正则都没改它，判据没有放行义务
			}
			checked++
			if !redactHeaderMayMatch(in) {
				t.Errorf("header 判据漏放行：redactHeaderTextCore(%q) 改动了它，但判据为假", in)
			}
		}
	}
	if checked == 0 {
		t.Fatalf("没有构造出任何一个能被 header 正则改动的输入，测试本身失效")
	}
	t.Logf("header 判据覆盖检查：%d 个「正则确实改动」的输入全部放行（候选 %d 个）",
		checked, len(candidates))
}

// TestF109JSONGateCoversEverySensitiveName 是 JSON 判据的安全根基。
//
// 语料由 sensitiveKey 自身的两张表（redactExactKeyNames / redactKeySuffixes）
// 驱动，而不是手写清单 —— 表是敏感键名的唯一权威，判据必须覆盖它的全部条目。
func TestF109JSONGateCoversEverySensitiveName(t *testing.T) {
	var names []string
	for n := range redactExactKeyNames {
		names = append(names, n)
	}
	for _, s := range redactKeySuffixes {
		names = append(names, s, "db_"+s, "my"+s, "x-"+s)
	}
	// 分隔符 / 大小写 / 复数形态（R55、F97 实测类别）。
	names = append(names,
		"apikey", "api_key", "api-key", "API_KEY", "X-Api-Key", "apiKey",
		"api_keys", "pem_keys", "passwords", "access_tokens", "secret_keys",
		"private_keys", "client_secrets", "app_secrets", "jwt_key", "jwtkey",
		"mysql_pwd", "root_pass", "user_pass", "db_password", "p_key", "s_key",
		"id_token", "refresh_token", "session_token", "csrf_token", "auth_token",
		"password_hash", "pwd_hash", "encryption_key", "signing_key",
		"consumer_key", "session_key", "app_secret", "client_secret", "api_secret")

	checked, unaccepted := 0, 0
	for _, name := range names {
		// 差分判定：只有真正则会改动的输入才有放行义务。
		for _, in := range []string{
			`{"` + name + `": "sk-live"}`,
			`{"` + name + `":"sk-live"}`,
			`{"outer": {"` + name + `": "sk-live"}}`,
		} {
			if redactJSONKVTextCore(in) == in {
				continue
			}
			checked++
			if !redactJSONKVMayMatch(in) {
				t.Errorf("JSON 判据漏放行：redactJSONKVTextCore(%q) 改动了它，但判据为假", in)
			}
			if got := RedactText(in); strings.Contains(got, "sk-live") {
				t.Errorf("端到端泄漏：RedactText(%q) = %q", in, got)
			}
		}
	}
	// 结构式交叉断言：两张表里每个 **sensitiveKey 接受** 的名字，都要能构造出被
	// 判据放行的输入。这一条不依赖正则是否恰好命中该形态。
	for n := range redactExactKeyNames {
		if !sensitiveKey(n) {
			t.Errorf("exact 表条目 %q 不被 sensitiveKey 接受，表本身不自洽", n)
			continue
		}
		if !redactJSONKVMayMatch(`{"` + n + `":"sk-live"}`) {
			t.Errorf("exact 名 %q 被敏感，但 JSON 判据为假", n)
		}
		unaccepted++
	}
	for _, suf := range redactKeySuffixes {
		if !sensitiveKey(suf) {
			// `key`/`auth` 等短词只在 exact 表命中，后缀表条目本身可能不被接受。
			continue
		}
		if !redactJSONKVMayMatch(`{"` + suf + `":"sk-live"}`) {
			t.Errorf("后缀 %q 被敏感，但 JSON 判据为假", suf)
		}
		unaccepted++
	}
	if checked == 0 {
		t.Fatalf("没有构造出任何一个能被 JSON 正则改动的输入，测试本身失效")
	}
	t.Logf("JSON 判据覆盖检查：%d 个「正则确实改动」的输入全部放行；另有 %d 个敏感名由结构式断言覆盖",
		checked, unaccepted)
}

// TestF109TextGateCoversEveryPass 逐 pass 断言「正则改动 ⇒ 判据放行」，并顺带做
// 端到端泄漏检查。这是三个判据各自的直接证据。
func TestF109TextGateCoversEveryPass(t *testing.T) {
	type probe struct {
		pass  string
		gate  func(string) bool
		core  func(string) string
		pre   func(string) bool
		ins   []string
		terms []string // 必须不复现的凭据字面量
	}
	probes := []probe{
		{
			pass: "keyword", gate: redactKeywordMayMatch,
			core:  redactKeywordReplaceAllUngated,
			pre:   func(s string) bool { return strings.Contains(s, "=") },
			terms: []string{"s3cret"},
			ins: []string{
				"password=s3cret", "api_key=s3cret", "POSTGRES_PASSWORD=s3cret",
				"DB_PASSWORD=s3cret", "MYSQL_ROOT_PASSWORD=s3cret", "mysql_pwd=s3cret",
				"root_pass=s3cret", "user_pass=s3cret", "db_password=s3cret",
				"[/api]password=s3cret", "'password=s3cret'", `"password=s3cret"`,
				"<password=s3cret>", "?options=-c%20password=s3cret",
				"?options=-c+password=s3cret", "env[POSTGRES_PASSWORD]=s3cret",
				"AWS_SECRET_ACCESS_KEY=s3cret", "SSH_PRIVATE_KEY=s3cret",
				"access_tokens=s3cret", "refresh_tokens=s3cret", "pem_keys=s3cret",
				`{"env":"POSTGRES_PASSWORD=s3cret"}`,
			},
		},
		{
			pass: "header", gate: redactHeaderMayMatch,
			core:  redactHeaderTextCore,
			pre:   func(s string) bool { return strings.ContainsRune(s, ':') },
			terms: []string{"sk-live-1"},
			ins: []string{
				"Authorization: Bearer sk-live-1", "[http] Authorization: Bearer sk-live-1",
				"proxy-authorization: sk-live-1", "authentication: sk-live-1",
				"x-api-key: sk-live-1", "X-Api-Key: sk-live-1", "x-auth-token: sk-live-1",
				"x-amz-security-token: sk-live-1", "api-key: sk-live-1",
				"Cookie: a=1; b=2; sessionid=sk-live-1", "Cookie: artex_token=sk-live-1",
				"Set-Cookie: session=sk-live-1; HttpOnly", "[auth] Set-Cookie: session=sk-live-1",
				"[llm]Authorization: Bearer sk-live-1",
				"headers=[Authorization: Bearer sk-live-1]",
			},
		},
		{
			pass: "json", gate: redactJSONKVMayMatch,
			core: redactJSONKVTextCore,
			pre: func(s string) bool {
				return strings.Contains(s, "{") || strings.Contains(s, `"`)
			},
			terms: []string{"sk-live-1"},
			ins: []string{
				`{"api_key":"sk-live-1"}`, `{"password":"sk-live-1"}`, `{"jwt":"sk-live-1"}`,
				`{"dsn":"sk-live-1"}`, `{"proxy":"sk-live-1"}`, `{"credential":"sk-live-1"}`,
				`{"credentials":"sk-live-1"}`, `{"accesstoken":"sk-live-1"}`,
				`{"accesskey":"sk-live-1"}`, `{"refreshtoken":"sk-live-1"}`,
				`{"idtoken":"sk-live-1"}`, `{"sessiontoken":"sk-live-1"}`,
				`{"authtoken":"sk-live-1"}`, `{"bearertoken":"sk-live-1"}`,
				`{"csrftoken":"sk-live-1"}`, `{"clientsecret":"sk-live-1"}`,
				`{"appsecret":"sk-live-1"}`, `{"consumerkey":"sk-live-1"}`,
				`{"sessionkey":"sk-live-1"}`, `{"signingkey":"sk-live-1"}`,
				`{"encryptionkey":"sk-live-1"}`, `{"apisecret":"sk-live-1"}`,
				`{"privatekeys":"sk-live-1"}`, `{"pwhash":"sk-live-1"}`,
				`{"passwordhash":"sk-live-1"}`, `{"api_keys":["sk-live-1"]}`,
				`{"pem_keys":"sk-live-1"}`, `{"outer":{"api_key":"sk-live-1"},"status":200}`,
			},
		},
	}
	for _, p := range probes {
		changed := 0
		for _, in := range p.ins {
			var want string
			if p.pre(in) {
				want = p.core(in)
			} else {
				want = in
			}
			if want == in {
				continue
			}
			changed++
			if !p.gate(in) {
				t.Errorf("%s 判据漏放行：对应正则改动了 %q（→ %q），但判据为假", p.pass, in, want)
			}
			got := RedactText(in)
			for _, term := range p.terms {
				if strings.Contains(got, term) {
					t.Errorf("%s: RedactText(%q) = %q，凭据 %q 仍为明文", p.pass, in, got, term)
				}
			}
		}
		if changed == 0 {
			t.Errorf("%s 探针没有构造出任何被正则改动的输入，测试本身失效", p.pass)
			continue
		}
		t.Logf("%s 判据：%d/%d 例被正则改动，判据全部放行", p.pass, changed, len(p.ins))
	}
}

// TestF109JSONHeadBytesCoversEveryBranch 逐分支比对首字节表：表里少了任何一个分支
// 的首字母，那一整类词就会被静默跳过（这正是「合并表」实测漏词的原因）。
func TestF109JSONHeadBytesCoversEveryBranch(t *testing.T) {
	branchWords := map[byte]string{
		'a': "apikey", 'b': "bearer", 'c': "credential", 'd': "dsn",
		'e': "encryptionkey", 'i': "idtoken", 'j': "jwt", 'k': "key",
		'p': "password", 'r': "refreshtoken", 's': "secret", 't': "token",
	}
	for head, word := range branchWords {
		if !redactJSONHeadBytes[head] {
			t.Errorf("首字节表少了 %q（代表词 %q）", head, word)
		}
		if !redactSpanHasCredWord(word, 0, len(word)) {
			t.Errorf("词 %q 首字节 %q 在表内，但扫描没命中 —— 表与 switch 漂移", word, head)
		}
		if !redactJSONCredWordAt(`{"` + word + `":"x"}`) {
			t.Errorf("词 %q 在引号内，但 redactJSONCredWordAt 没命中", word)
		}
	}
	for i := 0; i < 256; i++ {
		if !redactJSONHeadBytes[i] {
			continue
		}
		if _, ok := branchWords[byte(i)]; !ok {
			t.Errorf("首字节表含 %q，但没有对应代表词 —— 可能是漂移出来的死字节", byte(i))
		}
	}
}

// TestF109JSONGateCoversTableWords 走遍 sensitiveKey 的两张表，逐条要求 JSON 判据
// 认得出来。这是**完备性**断言（不是抽样）：判据如果漏掉任何一个凭据词，那一整类
// 键名就会被静默跳过 —— 实测中本测试抓到过 `proxy` 与 7 个多词条目
// （accesskey / refreshtoken / idtoken / …），它们都是「首字母表在、三字符前缀不在」
// 的形态。
//
// 同时验证 normalizeKey 的分隔符折叠面（`p-assword` / `se_cret`）：判据必须按
// 「忽略分隔符」的形态识别，否则 `{"p-assword":…}` 这类键名会漏掩。
func TestF109JSONGateCoversTableWords(t *testing.T) {
	// 判据对「未加引号的裸词」也应成立（redactSpanHasCredWord 只扫描给定区间）。
	recognises := func(name string) bool {
		return redactSpanHasCredWord(name, 0, len(name))
	}
	var missing []string
	check := func(name string, sensitive bool) {
		if !sensitive {
			return
		}
		if !recognises(name) && !recognises(strings.ToLower(name)) {
			missing = append(missing, name)
		}
	}
	for n := range redactExactKeyNames {
		check(n, sensitiveKey(n))
	}
	for _, s := range redactKeySuffixes {
		check(s, sensitiveKey(s))
		check("db_"+s, sensitiveKey("db_"+s))
	}
	if len(missing) > 0 {
		t.Fatalf("JSON 判据不认得这些被 sensitiveKey 接受的词（会被静默跳过）：%v", missing)
	}

	// 分隔符折叠面：把每个敏感词的两处位置插进 normalizeKey 会删掉的字符，
	// sensitiveKey 仍应接受，且判据必须放行。
	seps := []string{"_", "-", ".", ":", "/", " "}
	checked := 0
	for _, w := range []string{"password", "secret", "apikey", "token", "credential",
		"refreshtoken", "accesskey", "pwhash", "jwtkey", "sessiontoken"} {
		for _, sep := range seps {
			for i := 1; i < len(w); i++ {
				mut := w[:i] + sep + w[i:]
				if !sensitiveKey(mut) {
					continue
				}
				checked++
				if !recognises(mut) {
					t.Errorf("判据漏识别分隔符形态 %q（normalizeKey 后 = %q，sensitiveKey 接受）",
						mut, normalizeKey(mut))
				}
				in := `{"` + mut + `":"sk-live"}`
				if got := RedactText(in); strings.Contains(got, "sk-live") {
					t.Errorf("端到端泄漏：RedactText(%q) = %q", in, got)
				}
			}
		}
	}
	t.Logf("表完备性：两张表（exact %d + suffix %d）全部词被识别；另检查 %d 个分隔符折叠形态",
		len(redactExactKeyNames), len(redactKeySuffixes), checked)
}

// TestF109NestedJSONLimitationUnchanged 记录一个**修复前就存在**的限制：文本形态的
// JSON 正则对「对象值里再嵌一个对象」只会看外层键，内层敏感键被跳过
// （redactJSONKVRe 的值类 `[^,}\s]+` 先把 `{"api_key":"…"` 整段吃掉，键 `outer`
// 不敏感，于是内层不再被复查）。
//
// F109 不改这个行为：本测试断言与「修复前路径」逐字节一致，防止修复意外改变它。
// 也就是说这里记录的是既有缺口（结构化路径 RedactJSON / RedactValue 不受影响），
// 而不是本次引入的回归。
func TestF109NestedJSONLimitationUnchanged(t *testing.T) {
	cases := []string{
		`{"outer":{"api_key":"sk-live-1"},"status":200}`,
		`{"a":{"b":{"password":"sk-live-1"}}}`,
	}
	for _, in := range cases {
		want := redactTextPreF109(in)
		if got := RedactText(in); got != want {
			t.Errorf("嵌套 JSON 行为与修复前不一致：\n in   = %q\n got  = %q\n want = %q", in, got, want)
		}
		t.Logf("既有（未变更）行为：RedactText(%q) = %q", in, want)
	}
}

// --- 2. 非 ASCII 折叠面的经验推导 --------------------------------------------

// TestF109HeaderGateFoldRunes 从这三条正则**自己的字母表**出发做轨道扫描，再把这些
// rune 逐个替换进真实头名的每个位置，确认真正则真的会被骗到。两个方向都成立时，
// 判据「无条件放行这两个 rune」才是充分的。
func TestF109HeaderGateFoldRunes(t *testing.T) {
	letters := map[byte]bool{}
	for _, w := range []string{"authorization", "authentication", "api", "key",
		"token", "cookie", "set", "proxy", "amz", "security"} {
		for i := 0; i < len(w); i++ {
			letters[w[i]] = true
		}
	}
	inOrbit := func(r rune, set map[byte]bool) bool {
		if r < 0x80 {
			return set[byte(r)]
		}
		for f := unicode.SimpleFold(r); f != r; f = unicode.SimpleFold(f) {
			if f < 0x80 && set[byte(f)] {
				return true
			}
		}
		return false
	}
	var dangerous []rune
	for r := rune(0x80); r <= 0x2FFFF; r++ {
		if r >= 0xD800 && r <= 0xDFFF {
			continue
		}
		if inOrbit(r, letters) {
			dangerous = append(dangerous, r)
		}
	}
	if len(dangerous) == 0 {
		t.Fatalf("轨道扫描没有找到任何候选折叠 rune，测试本身失效")
	}
	t.Logf("(?i) 轨道扫描得到的候选折叠 rune：%v", dangerous)

	names := []string{"authorization", "proxy-authorization", "authentication",
		"x-api-key", "x-auth-token", "api-key", "cookie", "set-cookie"}
	fooled := map[rune]bool{}
	for _, name := range names {
		for i := 0; i < len(name); i++ {
			for _, r := range dangerous {
				mut := name[:i] + string(r) + name[i+1:]
				if mut == name {
					continue
				}
				in := " " + mut + ": sk-live-1"
				if redactHeaderTextCore(in) == in {
					continue
				}
				fooled[r] = true
				if !redactHeaderMayMatch(in) {
					t.Errorf("判据漏放行折叠形态：rune=U+%04X name=%q", r, mut)
				}
			}
		}
	}
	if len(fooled) == 0 {
		t.Fatalf("没有任何折叠 rune 能让 header 正则匹配，扫描或构造失效")
	}
	t.Logf("实测能骗过 header 正则的折叠 rune：%v（判据全部无条件放行）", fooled)
	// 判据放行的集合必须是实测集合的超集。
	for r := range fooled {
		if !redactHeaderMayMatch(" " + string(r) + ": sk-live") {
			t.Errorf("rune U+%04X 会被正则折叠匹配，但判据没放行", r)
		}
	}
}

// TestF109JSONGateFoldRunes 钉住 sensitiveKey 侧的非 ASCII 面。与 header 不同：
// JSON 判定走 sensitiveKey → normalizeKey → strings.ToLower，所以危险集合由
// unicode.ToLower 决定，而不是 regexp 的 SimpleFold。
func TestF109JSONGateFoldRunes(t *testing.T) {
	var lowering []rune
	for r := rune(0x80); r <= 0x2FFFF; r++ {
		if r >= 0xD800 && r <= 0xDFFF {
			continue
		}
		if l := unicode.ToLower(r); l >= 'a' && l <= 'z' {
			lowering = append(lowering, r)
		}
	}
	if len(lowering) == 0 {
		t.Fatalf("没有找到任何 ToLower 折到 ASCII 的 rune，测试本身失效")
	}
	t.Logf("unicode.ToLower 折到 ASCII 小写字母的 rune：%v", lowering)

	names := []string{"password", "api_key", "apikey", "token", "secret", "pwd",
		"jwt", "pem_keys", "credentials", "cookie", "dsn", "bearer"}
	fooled := map[rune]bool{}
	for _, name := range names {
		for i := 0; i < len(name); i++ {
			for _, r := range lowering {
				mut := name[:i] + string(r) + name[i+1:]
				if mut == name || !sensitiveKey(mut) {
					continue
				}
				fooled[r] = true
				in := `{"` + mut + `":"sk-live"}`
				if redactJSONKVTextCore(in) == in {
					t.Errorf("sensitiveKey(%q)=true 但 redactJSONKVTextCore 没改动 %q", mut, in)
				}
				if !redactJSONKVMayMatch(in) {
					t.Errorf("JSON 判据漏放行：sensitiveKey(%q)=true，但判据为假", mut)
				}
			}
		}
	}
	if len(fooled) == 0 {
		t.Fatalf("没有任何 ToLower 折叠 rune 能让 sensitiveKey 接受，测试本身失效")
	}
	t.Logf("实测能让 sensitiveKey 接受的折叠 rune：%v（判据全部无条件放行）", fooled)
	for r := range fooled {
		if !redactJSONKVMayMatch("{\"" + string(r) + "api_key\":\"x\"}") {
			t.Errorf("rune U+%04X 参与 sensitiveKey 判定，但 JSON 判据没放行", r)
		}
	}
}

// --- 3. 实测泄漏场景逐条回归（R46 / R55 / F83 / F97） ------------------------

// TestF109LeakScenarios 覆盖 header / cookie / JSON / DSN / 关键字五类真实泄漏形态。
func TestF109LeakScenarios(t *testing.T) {
	const secret = "sk-live-DEADBEEF"
	cases := []struct {
		name string
		in   string
		keep string
	}{
		// header 形态
		{"Authorization Bearer", "[http] Authorization: Bearer " + secret, "[http]"},
		{"Authorization 紧贴 tag", "[llm]Authorization: Bearer " + secret, "[llm]"},
		{"authorization 小写 Basic", "[code] authorization: Basic " + secret, "[code]"},
		{"proxy-authorization", "proxy-authorization: " + secret, "proxy-authorization:"},
		{"X-Api-Key", "[mcp] x-api-key: " + secret, "[mcp]"},
		{"X-Auth-Token", "x-auth-token: " + secret, "x-auth-token:"},
		{"x-amz-security-token", "x-amz-security-token: " + secret, "x-amz-security-token:"},
		{"api-key", "api-key: " + secret, "api-key:"},
		{"方括号形态", "headers=[Authorization: Bearer " + secret + "]", "headers=["},
		{"Cookie", "[http] Cookie: artex_token=" + secret, "[http]"},
		// Cookie 的 value 整段掩掉是**修复前**就有的口径（见 redactCookieHeaderRe
		// 注释：被掩的凭据可能不在第一段），所以这里只断言凭据不复现。
		{"Cookie 多段", "Cookie: a=1; b=2; sessionid=" + secret, "Cookie:"},
		{"Set-Cookie", "[auth] Set-Cookie: session=" + secret + "; HttpOnly", "HttpOnly"},
		// JSON 形态
		{"JSON api_key", `{"api_key":"` + secret + `"}`, `"api_key"`},
		{"JSON password", `{"password":"` + secret + `"}`, `"password"`},
		// 平铺 JSON：redactJSONKVText 能覆盖的形态（嵌套形态见
		// TestF109NestedJSONLimitationUnchanged 记录的既有缺口）。
		{"JSON 平铺多键", `{"user":"u","api_key":"` + secret + `","status":200}`, `"status":200`},
		{"JSON 复数键", `{"api_keys":["` + secret + `"]}`, `"api_keys"`},
		{"JSON env 内嵌", `{"env":"POSTGRES_PASSWORD=` + secret + `"}`, `"env"`},
		{"JSON 分隔符折叠键", `{"p-assword":"` + secret + `"}`, `"p-assword"`},
		// DSN
		{"DSN userinfo", "postgres://u:" + secret + "@h/db", "postgres://u:"},
		{"DSN 查询参数", "postgres://u@h/db?options=-c password=" + secret, "postgres://u@h/db"},
		// F97 / F83 关键字形态（F101 层，本任务不得削弱）
		{"F97 POSTGRES_PASSWORD", "POSTGRES_PASSWORD=" + secret, "POSTGRES_PASSWORD="},
		{"F97 DB_PASSWORD", "DB_PASSWORD=" + secret, "DB_PASSWORD="},
		{"F97 MYSQL_ROOT_PASSWORD", "MYSQL_ROOT_PASSWORD=" + secret, "MYSQL_ROOT_PASSWORD="},
		{"F97 mysql_pwd", "mysql_pwd=" + secret, "mysql_pwd="},
		{"F97 root_pass", "root_pass=" + secret, "root_pass="},
		{"F97 user_pass", "user_pass=" + secret, "user_pass="},
		{"F97 db_password", "db_password=" + secret, "db_password="},
		{"F83 URL 编码空格", "?options=-c%20password=" + secret, "options=-c"},
		{"F83 URL 编码加号", "?options=-c+password=" + secret, "options=-c"},
		{"F83 紧凑方括号", "[/api]password=" + secret, "[/api]"},
		{"F83 单引号", "'password=" + secret + "'", "'"},
		{"F83 双引号", `"password=` + secret + `"`, `"`},
		{"F83 尖括号", "<password=" + secret + ">", "<"},
	}
	for _, c := range cases {
		got := RedactText(c.in)
		if strings.Contains(got, secret) {
			t.Errorf("%s: RedactText(%q) = %q，凭据仍为明文", c.name, c.in, got)
		}
		if !strings.Contains(got, c.keep) {
			t.Errorf("%s: RedactText(%q) = %q，丢了非敏感片段 %q", c.name, c.in, got, c.keep)
		}
		if !strings.Contains(got, RedactedMask) {
			t.Errorf("%s: RedactText(%q) = %q，没有出现掩码 %q", c.name, c.in, got, RedactedMask)
		}
	}
}

// --- 4. 误伤 + 幂等 ----------------------------------------------------------

// TestF109BenignLogLinesUnchanged 用真实日志形状做逐字节断言。
func TestF109BenignLogLinesUnchanged(t *testing.T) {
	lines := []string{
		"level=info ts=2026-11-14T20:00:00Z msg=handled GET /api/tasks 200 12ms",
		`{"level":"info","msg":"handled","path":"/api/tasks","status":200,"duration_ms":12}`,
		"db pool stats idle=3 inuse=1 max=32",
		"2026-11-14 21:01:07 INFO [planner] 步骤 3/7 完成，正在分析目标资产",
		"时间戳 2026-11-13 10:44:21 状态: 完成",
		"max_tokens=4096 output_tokens=128",
		"tool_key=sqlmap name=profile-1",
		"authentication_method=jwt",
		"password_policy=strict",
		"bypass=1 compass=2 passenger=3",
		"GET /api/v1/tasks?page=1&size=20 HTTP/1.1",
		"model: gpt-4 note: ok scope: task host: db1 user: artex",
		`{"model":"gpt-4","note":"ok","status":"done"}`,
		"combat report: 3 targets noted, 12 assets scanned",
		"nkey=autumn-27 company_id=7",
		"[planner] 步骤 3/7 完成",
	}
	for _, in := range lines {
		if got := RedactText(in); got != in {
			t.Errorf("普通行被误伤：\n in = %q\n got= %q", in, got)
		}
	}
}

// TestF109Idempotent 幂等：脱敏结果再脱敏一次必须不变。
func TestF109Idempotent(t *testing.T) {
	inputs := []string{
		bEqColon, bEqJSON, bEqOnly, bColon,
		"Authorization: Bearer sk-live-1",
		`{"api_key":"sk-live-1"}`,
		"Cookie: a=1; sessionid=sk-live-1",
		"Set-Cookie: session=sk-live-1; HttpOnly",
		"postgres://u:sk-live-1@h/db",
		"POSTGRES_PASSWORD=sk-live-1",
		"[/api]password=sk-live-1",
		"[llm]Authorization: Bearer sk-live-1",
	}
	for _, in := range inputs {
		once := RedactText(in)
		if twice := RedactText(once); once != twice {
			t.Errorf("不幂等：\n in   = %q\n once = %q\n twice= %q", in, once, twice)
		}
	}
}

// --- 5. 差分健全性：单字节变异穷举 -------------------------------------------

// TestF109GateBruteForceSoundness 用穷举单字节变异做无差别搜捕：对任何输入，只要
// **修复前路径**（redactTextUngated）会改动它，redactText 就必须产出完全相同的串。
// 这是「只做减法」的最强形式，覆盖手写用例想不到的形态。
func TestF109GateBruteForceSoundness(t *testing.T) {
	seeds := []string{
		"", "a", "password=x", "api_key=x", "Authorization: Bearer x",
		"Cookie: a=1; b=2", "Set-Cookie: s=x", "x-api-key: x", "api-key: x",
		`{"api_key":"x"}`, `{"password":"x"}`, "postgres://u:p@h/db",
		"level=info ts=2026-11-14T20:00:00Z msg=handled GET /api/tasks 200 12ms",
		"db pool stats idle=3 inuse=1 max=32", "max_tokens=4096",
		"authentication_method=jwt", "password_policy=strict", "bypass=1",
		"2026-11-14 21:01:07 INFO [planner] step 3/7", "时间戳 2026-11-13 状态: 完成",
		"x-auth-token: x", "proxy-authorization: x", "authentication: x",
		`{"credentials":"x"}`, `{"refreshtoken":"x"}`, `{"accesskey":"x"}`,
		"P_KEY=x", "p_key=x", "S_KEY=x", "[a]password=x",
	}
	bytesToTry := []byte{0, '=', ':', '"', '{', '}', '-', '_', '.', ' ', '\t', '\n',
		'a', 'k', 'p', 's', 't', 'x', 'c', 'A', 'K', 'P', ';', ',', '(', ')',
		'[', ']', '\'', '<', '>', '%', '+', '/', '?', '&', 'd', 'e', 'i', 'j', 'r', 'b'}
	checked, changed := 0, 0
	for _, seed := range seeds {
		for _, cb := range bytesToTry {
			for pos := 0; pos <= len(seed); pos++ {
				in := seed[:pos] + string(cb) + seed[pos:]
				checked++
				want := redactTextPreF109(in)
				if want == in {
					continue
				}
				changed++
				if got := RedactText(in); got != want {
					t.Errorf("行为差异：\n in   = %q\n got  = %q\n want = %q", in, got, want)
				}
			}
			for pos := 0; pos < len(seed); pos++ {
				in := seed[:pos] + string(cb) + seed[pos+1:]
				checked++
				want := redactTextPreF109(in)
				if want == in {
					continue
				}
				changed++
				if got := RedactText(in); got != want {
					t.Errorf("行为差异：\n in   = %q\n got  = %q\n want = %q", in, got, want)
				}
			}
		}
	}
	t.Logf("穷举变异：检查 %d 例，其中 %d 例被修复前路径改动（全部逐字节一致）", checked, changed)
	if changed == 0 {
		t.Fatalf("没有任何变异被修复前路径改动，测试本身失效")
	}
}

// --- 6. 基准（前后对比留档，便于复测） --------------------------------------

func BenchmarkF109HeaderMayMatchOnly(b *testing.B) {
	for i := 0; i < b.N; i++ {
		redactHeaderMayMatch(bEqColon)
	}
}

func BenchmarkF109JSONMayMatchOnly(b *testing.B) {
	for i := 0; i < b.N; i++ {
		redactJSONKVMayMatch(bEqJSON)
	}
}

func BenchmarkF109RedactTextRealCredential(b *testing.B) {
	line := "[llm] Authorization: Bearer sk-live-abcdefghijklmnop\n"
	b.SetBytes(int64(len(line)))
	for i := 0; i < b.N; i++ {
		RedactText(line)
	}
}

// BenchmarkF109BeforeAfter 在**同一次运行内**对比「修复前路径」与「修复后路径」，
// 消除跨会话的机器负载漂移。这是 F102 三桶的公平前后对比。
func BenchmarkF109BeforeAfter(b *testing.B) {
	buckets := []struct {
		name string
		in   string
	}{
		{"EqColon", bEqColon},
		{"EqJSON", bEqJSON},
		{"EqOnly", bEqOnly},
		{"Colon", bColon},
		{"BenignPlain", "2026-11-14 21:01:07 INFO [planner] 步骤 3/7 完成"},
	}
	for _, bk := range buckets {
		b.Run("preF109/"+bk.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				redactTextPreF109(bk.in)
			}
		})
		b.Run("f109/"+bk.name, func(b *testing.B) {
			b.ReportAllocs()
			for i := 0; i < b.N; i++ {
				RedactText(bk.in)
			}
		})
	}
}
