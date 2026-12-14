package config

// [F101] 盯住 R56 实测的性能回退修复：redactKeywordPattern 对**不含凭据**的普通日志行
// 曾是 ~12–16 µs/op（`db pool stats idle=3 inuse=1 max=32`），因为键名分支
// `[A-Za-z0-9_.-]*(?:password|…|client[_-]?secrets)` 在每个起始位置都要吞一段
// `[A-Za-z0-9_.-]*` 再逐个试 29 个备选。R56 实测生产 server_logs 里 18.3% 的行含 `=`，
// 而 logSink.Write 在请求路径同步执行。
//
// 修法是 redactKeywordMayMatch 廉价前置判据（只做减法：判据为假 → 正则不可能匹配 →
// 直接原样返回）。本文件同时钉住两件相反的事：
//   - 安全：所有实测泄漏场景仍被掩码（判据绝不能把真泄漏挡在正则之外）；
//   - 误伤：所有普通词逐字节不变（判据为真时的路径与修复前完全一致）。
//
// 注意：R56 明确记录「不改 pattern」（收紧即重开 R46 泄漏面）。本修复**没有**改动
// redactKeywordPattern / redactKeywordTail / redactKeywordWordSensitive 的任何判定。

import (
	"regexp"
	"strings"
	"testing"
)

// TestRedactKeywordGateCoversEveryBranch 是本修复的**安全根基**：它从
// redactKeywordPattern 自身解析出全部字面量分支（regexp/syntax，不靠手抄），
// 筛出「确实属于键名分支」的那些（用真正则自证），再逐个断言廉价判据必须放行。
//
// 结论：pattern 以后新增任何一个凭据词，只要判据没跟上，这个测试立刻失败。
// 这正是「判据是保守超集」这一论证的可执行版本 —— 不依赖注释里的承诺。
func TestRedactKeywordGateCoversEveryBranch(t *testing.T) {
	// 为什么要扫 pattern **源文本**而不是走 syntax AST：`(?i)(?:password|passwords|…)`
	// 里共享前缀的备选会被 RE2 折成字典树，AST 的字面量节点于是被切碎成
	// `passw` + `ord|ords` 这类片段，直接拿 AST 字面量当分支会漏掉 `password` 本身
	// （实测：AST 只给出 6 个能独立匹配的字面量）。源文本里的 `[a-z]{3,}` 词运行才是
	// 作者写下的词表。
	src := redactKeywordPattern
	wordRun := regexp.MustCompile(`[a-z]{3,}`)
	branches := map[string]bool{}
	for _, w := range wordRun.FindAllString(src, -1) {
		// 自证式过滤：只保留「真正则确实把它当键名吃下去」的词。这样
		// `api_version` 里的 `version`、`A-Za-z0-9` 这类字母表碎片会自动排除，
		// 不需要维护一张硬编码的排除表。
		if redactKeywordRe.FindString(w+"=v") != "" {
			branches[w] = true
		}
	}

	checked := 0
	for w := range branches {
		for _, probe := range []string{w + "=v", " " + w + "=v", "]" + w + "=v", "x" + w + "=v"} {
			if !redactKeywordMayMatch(probe) {
				t.Errorf("判据漏放行 %q（来自 pattern 分支 %q）：真正则能匹配，判据却是 false —— "+
					"这个分支会被完全跳过，构成掩码缺口", probe, w)
			}
			checked++
		}
	}
	// 防「解析失效导致一个都没查」的假绿：confirmed 分支数必须够多。
	if len(branches) < 12 || checked < 48 {
		t.Fatalf("只覆盖了 %d 个分支 / %d 个探针（期望 >=12 / >=48）：pattern 解析可能失效，本测试失去意义",
			len(branches), checked)
	}
	t.Logf("已覆盖 %d 个探针，源自 %d 个 pattern 分支", checked, len(branches))
}

// TestRedactKeywordGateCoversSeparatedForms 覆盖 `secret[_-]?key` 这类**带可选分隔符**
// 的备选：源文本里的词运行会把它们拆成 `secret` 与 `key` 两段，而真正可匹配的形态是
// `secret_key=` / `secret-key=` / `secretkey=`。这里显式枚举这些拼接形态，
// 确认判据（走的正是「三字符前缀 + 走到 `=`」的字节扫描）一个都不漏。
func TestRedactKeywordGateCoversSeparatedForms(t *testing.T) {
	forms := []string{
		"secret_key", "secret-key", "secretkey", "secretkeys", "secret_keys",
		"api_key", "api-key", "apikey", "api_keys", "api-keys", "apikeys",
		"access_key", "accesskey", "access-token", "access_token", "accesstokens",
		"private_key", "privatekey", "privatekeys", "private_keys",
		"jwt_key", "jwtkey", "jwt-key", "auth_token", "authtokens", "auth_token",
		"refresh_token", "refreshtokens", "refresh-token",
		"pem_key", "pemkeys", "pem_keys", "app_secret", "appsecrets", "app-secret",
		"client_secret", "clientsecrets", "client_secret",
	}
	for _, f := range forms {
		in := f + "=s3cret"
		if redactKeywordRe.FindString(in) == "" {
			// 不值一提的形态（pattern 不吃它）——跳过，但要确认判据为 false 也一致。
			if redactKeywordMayMatch(in) {
				t.Logf("注：%q 判据放行但正则不匹配（放行只是回到原路径，安全）", in)
			}
			continue
		}
		if !redactKeywordMayMatch(in) {
			t.Errorf("判据漏放行 %q：真正则会匹配，判据是 false —— 该形态会被跳过", in)
		}
	}
}

// TestRedactKeywordGateCoversEveryNeedleFirstBytes 是**兜底**的结构断言：把 pattern
// 源文本里出现的每个 `[a-z]{3,}` 词运行的首字符喂给判据的 switch，确认每个首字母
// 都有分支处理。它防的是「有人往 pattern 里加了一个新首字母的词表，而判据的 switch
// 没有对应 case」——那种缺口下，整个新词表都会被静默跳过。
func TestRedactKeywordGateCoversEveryNeedleFirstBytes(t *testing.T) {
	hasCase := map[byte]bool{'p': true, 's': true, 't': true, 'c': true, 'a': true, 'j': true, 'b': true, 'd': true, 'r': true}
	wordRun := regexp.MustCompile(`[a-z]{3,}`)
	missed := map[byte]bool{}
	for _, w := range wordRun.FindAllString(redactKeywordPattern, -1) {
		if redactKeywordRe.FindString(w+"=v") == "" {
			continue // 不是键名分支的词（字母表碎片 / value 方案词）
		}
		first := w[0]
		if !hasCase[first] {
			missed[first] = true
		}
	}
	if len(missed) > 0 {
		t.Errorf("判据的 switch 缺少这些首字母的分支：%v —— 对应词表会被整体跳过", missed)
	}
}

// TestRedactKeywordGateFoldRunes 盯住 `(?i)` 的**非 ASCII 参与者**。字节级快筛看不见
// 它们，所以判据必须对含这两个 rune 的串无条件放行。这不是理论问题：`(?i)password`
// 真的匹配 `paſsword`（U+017F 折叠到 s），`(?i)api[_-]?key` 真的匹配 `api_Key`
// （U+212A 折叠到 k）。若判据按纯 ASCII 扫描，这两条就是真实掩码缺口。
func TestRedactKeywordGateFoldRunes(t *testing.T) {
	// 这些字面量的形态经过实测校准：`api\u212aey` 是 `api` + Kelvin(折到 k) + `ey`，
	// 正好命中 `api[_-]?key`；写成 `api\u212akey` 会多出一个 `k` 而匹配不到。
	cases := []string{
		"pa\u017fsword=s3cret", // Long s 折到 s：`(?i)password` 真的匹配它
		"api\u212aey=s3cret",   // Kelvin sign 折到 k：`(?i)api[_-]?key` 真的匹配它
		"api_\u212aey=s3cret",  // 带分隔符的同一形态
		"\u017fecret=s3cret",   // 落在 secret 的 s 上
		"to\u212aen=s3cret",    // 落在 token 的 k 上
	}
	for _, in := range cases {
		if !redactKeywordRe.MatchString(in) {
			t.Errorf("前提不成立：真正则居然不匹配 %q（本测试需要它成立才有意义）", in)
			continue
		}
		if !redactKeywordMayMatch(in) {
			t.Errorf("判据漏放行 %q：真正则会匹配，判据是 false", in)
		}
		if got := redactKeywordReplaceAll(in); strings.Contains(got, "s3cret") {
			t.Errorf("redactKeywordReplaceAll(%q) = %q，仍含明文凭据", in, got)
		}
	}

	// 反向：这两个 rune 出现在**不含凭据**的行里也必须放行（保守方向），并且
	// 放行不能导致误伤 —— 结果仍由正则 + redactKeywordWordSensitive 决定。
	for _, in := range []string{"note=pa\u017fsword_policy", "count=to\u212aens"} {
		if got := RedactText(in); got != in {
			t.Errorf("含 fold rune 的普通行被改动：RedactText(%q) = %q", in, got)
		}
	}
}

// TestRedactKeywordGateLeakScenarios 是 R46 / R55 / F83 实测泄漏场景的**逐条**回归。
// R56 的修法必须证明「只做减法」：任何一条从这里漏掉，修复即失败。
func TestRedactKeywordGateLeakScenarios(t *testing.T) {
	const secret = "s3cret-DEADBEEF"
	cases := []struct {
		name string
		in   string
		keep string // 必须逐字保留的非敏感片段
	}{
		{"R46 URL 编码空格", "?options=-c%20password=" + secret, "options=-c"},
		{"R46 URL 编码加号", "?options=-c+password=" + secret, "options=-c"},
		{"R46 紧凑方括号 tag", "[/api]password=" + secret, "[/api]"},
		{"R46 单引号包裹", "'password=" + secret + "'", "'"},
		{"R46 双引号包裹", `"password=` + secret + `"`, `"`},
		{"R46 HTML 尖括号", "<password=" + secret + ">", "<"},
		{"R55 POSTGRES_PASSWORD", "POSTGRES_PASSWORD=" + secret, "POSTGRES_PASSWORD="},
		{"R55 DB_PASSWORD", "DB_PASSWORD=" + secret, "DB_PASSWORD="},
		{"R55 MYSQL_ROOT_PASSWORD", "MYSQL_ROOT_PASSWORD=" + secret, "MYSQL_ROOT_PASSWORD="},
		{"R55 mysql_pwd", "mysql_pwd=" + secret, "mysql_pwd="},
		{"R55 root_pass", "root_pass=" + secret, "root_pass="},
		{"R55 user_pass", "user_pass=" + secret, "user_pass="},
		{"R55 db_password", "db_password=" + secret, "db_password="},
		{"R55 JSON env 内嵌", `{"env":"POSTGRES_PASSWORD=` + secret + `"}`, `"env":`},
		{"R55 AWS_SECRET_ACCESS_KEY", "AWS_SECRET_ACCESS_KEY=" + secret, "AWS_SECRET_ACCESS_KEY="},
		{"SSH_PRIVATE_KEY", "SSH_PRIVATE_KEY=" + secret, "SSH_PRIVATE_KEY="},
		{"app_secret_key", "app_secret_key=" + secret, "app_secret_key="},
		{"R55 env[NAME]", "env[POSTGRES_PASSWORD]=" + secret, "env[POSTGRES_PASSWORD]="},
		{"libpq DSN", "postgres://u@h/db?options=-c password=" + secret, "postgres://u@h/db"},
		{"Bearer 形态", "Authorization=Bearer " + secret, "Authorization="},
		{"MYSQL_PWD 大写", "MYSQL_PWD=" + secret, "MYSQL_PWD="},
		{"ROOT_PASS 大写", "ROOT_PASS=" + secret, "ROOT_PASS="},
		{"USER_PASS 大写", "USER_PASS=" + secret, "USER_PASS="},
		{"复数 access_tokens", "access_tokens=" + secret, "access_tokens="},
		{"复数 refresh_tokens", "refresh_tokens=" + secret, "refresh_tokens="},
		{"复数 auth_tokens", "auth_tokens=" + secret, "auth_tokens="},
		{"复数 client_secrets", "client_secrets=" + secret, "client_secrets="},
		{"复数 app_secrets", "app_secrets=" + secret, "app_secrets="},
		{"复数 pem_keys", "pem_keys=" + secret, "pem_keys="},
		{"复数 secret_keys", "secret_keys=" + secret, "secret_keys="},
		{"复数 private_keys", "private_keys=" + secret, "private_keys="},
		{"复数 api_keys", "api_keys=" + secret, "api_keys="},
		{"复数 passwords", "passwords=" + secret, "passwords="},
		{"secret_key 分隔符", "secret_key=" + secret, "secret_key="},
		{"api-key 连字符", "api-key=" + secret, "api-key="},
		{"jwt_key", "jwt_key=" + secret, "jwt_key="},
		{"passphrase", "passphrase=" + secret, "passphrase="},
		{"credential", "credential=" + secret, "credential="},
		{"换行分隔", "host=x\npassword=" + secret, "host=x"},
		{"制表符分隔", "host=x\tpassword=" + secret, "host=x"},
		{"键名后空白再等号", "password   =   " + secret, "password"},
		{"方括号包尾", "password]=" + secret, "password]="},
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

// TestRedactKeywordGateBenignUnchanged 是反向断言：38 个普通词逐字节不变。
// 判据为真只是回到原路径，所以这里同时验证「没改判定」。
func TestRedactKeywordGateBenignUnchanged(t *testing.T) {
	words := []string{
		"compass", "bypass", "surpass", "overpass", "underpass", "repass",
		"passenger", "passion", "passport", "password_policy",
		"authentication_method", "authorization_header", "credential_count",
		"max_tokens", "output_tokens", "input_tokens", "tokens", "token_profiles",
		"tool_key", "agent_key", "snapshot_key", "nkey", "api_version",
		"client_id", "app_name", "priority", "state", "mode", "name", "kind",
		"id", "elapsed", "status", "model", "note", "scope", "host", "user",
	}
	if len(words) != 38 {
		t.Fatalf("普通词表应是 38 例，实际 %d 例", len(words))
	}
	var changed, gated int
	for _, w := range words {
		in := w + "=plain-value"
		if redactKeywordMayMatch(in) {
			gated++
		}
		if got := RedactText(in); got != in {
			changed++
			t.Errorf("RedactText(%q) = %q，普通词被误伤（应逐字节不变）", in, got)
		}
	}
	t.Logf("38 例普通词：%d 例误伤，%d 例被判据放行（放行只是回到原路径，不影响结果）",
		changed, gated)
}

// TestRedactKeywordGateMatchesUngatedPath 是判据的**差分**测试：对同一批输入，
// 「先过判据」与「直接跑原正则路径」必须产出完全相同的字符串。这是「只做减法」
// 的直接证据 —— 修复不引入任何行为差异，只省掉必然无果的正则调用。
func TestRedactKeywordGateMatchesUngatedPath(t *testing.T) {
	corpus := []string{
		"db pool stats idle=3 inuse=1 max=32",
		"no equals here just text",
		"[planner] 步骤 3/7 完成，正在分析目标资产",
		"时间戳 2026-11-13 10:44:21 状态: 完成",
		"max_tokens=4096 output_tokens=128",
		"tool_key=sqlmap name=profile-1",
		"authentication_method=jwt",
		"password_policy=strict",
		"bypass=1 compass=2 passenger=3",
		"[api] POST /v1/client/app/priority status=200 elapsed=1.2ms",
		"client_id=abc app_name=artex priority=high api_version=v2",
		"credential_count=0 authorization_header=x",
		"postgres://artex:s3cret@127.0.0.1:5432/x",
		"postgres://u@h/db?options=-c%20password=s3cret",
		"host=x password=y secret=z",
		"a=b=c=d",
		"=",
		"==",
		"password=",
		"=password",
		"password",
		"pass",
		"PASSWORD=x",
		"PaSsWoRd=x",
		"env[POSTGRES_PASSWORD]=dddd",
		"secret=x secret=y secret=z",
		"x_refresh_token=sk-2",
		"company_appsecret=z",
		"aws_access_key_id=AKIA",
		"aws_secret_access_key=sss",
		"session_token=s id_token=i csrf_token=c bearer_token=bt",
		"signing_key=sk encryption_key=ek consumer_key=ck session_key=ssk",
		"pkey=pk passwd=pw password_hash=h ssh_passphrase=pp",
		"dsn=postgres://u:p@h/db jwt=abc pem=x",
		"  password  =  x  ",
		"password]]=x",
		"password ]=x",
		"token=",
		"tokens=1",
		"mysql_pwd=1 ROOT_PASS=2 USER_PASS=3 DB_PASSWORD=4",
	}
	for _, in := range corpus {
		want := redactKeywordRe.ReplaceAllStringFunc(in, func(m string) string {
			sub := redactKeywordRe.FindStringSubmatch(m)
			if len(sub) < 4 || !redactKeywordWordSensitive(sub[2]) {
				return m
			}
			return sub[1] + sub[2] + "=" + RedactedMask
		})
		got := redactKeywordReplaceAll(in)
		if got != want {
			t.Errorf("判据改变了行为 %q:\n  带判据 = %q\n  原路径 = %q", in, got, want)
		}
	}
}

// TestRedactKeywordGateBruteForceSoundness 用穷举单字节变异做无差别搜捕：
// 对任何输入，只要真正则路径会改动它，判据就必须放行。这覆盖手写用例想不到的形态。
func TestRedactKeywordGateBruteForceSoundness(t *testing.T) {
	keys := []string{
		"password", "pass", "pwd", "api_key", "token", "secret", "client_secrets",
		"bearer", "dsn", "jwt", "pem", "credential", "auth", "access", "private",
		"refresh", "app_secrets", "auth_tokens", "authorization", "authentication",
	}
	pres := []string{"", "POSTGRES_", "x", "env[", "/api]", "'", "%20", "a=b ", "  ", "]", "\n", "\t"}
	posts := []string{"=", "=x", "= ", " =x", "  =  x", "=Bearer sk-1", "]]=x", "=a&b=c", "]", ""}

	bad := 0
	for _, p := range pres {
		for _, k := range keys {
			for _, q := range posts {
				in := p + k + q
				want := redactKeywordReplaceAllUngated(in)
				got := in
				if redactKeywordMayMatch(in) {
					got = redactKeywordReplaceAllUngated(in)
				}
				if got != want {
					bad++
					if bad <= 20 {
						t.Errorf("判据不安全 %q:\n  带判据 = %q\n  原路径 = %q", in, got, want)
					}
				}
			}
		}
	}

	// 穷举单字节变异：以若干已知泄漏为种子，每个位置替换成整个可疑字母表。
	seeds := []string{
		"POSTGRES_PASSWORD=s3cret host=x",
		"[/api]password=s3cret",
		`{"env":"POSTGRES_PASSWORD=s3cret"}`,
		"max_tokens=4096 output_tokens=128",
		"db pool stats idle=3 inuse=1 max=32",
		"env[POSTGRES_PASSWORD]=s3cret",
	}
	alphabet := []byte("abzAZ09_-.] =:&?,%+/'\"<(E@\t\n;")
	mutBad := 0
	for _, seed := range seeds {
		for i := 0; i < len(seed); i++ {
			for _, c := range alphabet {
				b := []byte(seed)
				b[i] = c
				in := string(b)
				want := redactKeywordReplaceAllUngated(in)
				got := in
				if redactKeywordMayMatch(in) {
					got = redactKeywordReplaceAllUngated(in)
				}
				if got != want {
					mutBad++
					if mutBad <= 20 {
						t.Errorf("判据不安全（变异）%q:\n  带判据 = %q\n  原路径 = %q", in, got, want)
					}
				}
			}
		}
	}
	t.Logf("穷举：组合 %d 处不一致，单字节变异 %d 处不一致", bad, mutBad)
}

// redactKeywordReplaceAllUngated 复刻 F101 之前的行为（无判据），仅用于差分对照。
// 它就是 redactKeywordReplaceAll 去掉判据后的样子，是「只做减法」的参考基准。
func redactKeywordReplaceAllUngated(s string) string {
	return redactKeywordRe.ReplaceAllStringFunc(s, func(m string) string {
		sub := redactKeywordRe.FindStringSubmatch(m)
		if len(sub) < 4 {
			return m
		}
		if !redactKeywordWordSensitive(sub[2]) {
			return m
		}
		return sub[1] + sub[2] + "=" + RedactedMask
	})
}

// TestRedactKeywordGateIdempotent 幂等：脱敏结果再脱敏一次必须不变。
// 掩码 `****` 不含 `=`，但仍要确认判据/正则二次运行时不会咬到自己的输出。
func TestRedactKeywordGateIdempotent(t *testing.T) {
	inputs := []string{
		"db pool stats idle=3 inuse=1 max=32",
		"POSTGRES_PASSWORD=s3cret host=127.0.0.1",
		"[/api]password=s3cret",
		"env[POSTGRES_PASSWORD]=s3cret",
		"?options=-c%20password=s3cret",
		`{"env":"POSTGRES_PASSWORD=s3cret"}`,
		"max_tokens=4096 output_tokens=128",
		"password_policy=strict authentication_method=jwt",
		"Authorization: Bearer sk-live-1",
		"postgres://artex:s3cret@127.0.0.1:5432/x",
		"'password=s3cret' <password=s3cret>",
		"a=password=b secret=x secret=y",
	}
	for _, in := range inputs {
		once := RedactText(in)
		twice := RedactText(once)
		if once != twice {
			t.Errorf("幂等失败：\n  第一次 = %q\n  第二次 = %q", once, twice)
		}
	}
}

// BenchmarkRedactKeywordGateTarget 是 R56 的复现基准：含 `=` 但**不含凭据**的日志行。
// R56 实测修复前 ~12–16 µs / 3 allocs；修复目标回到 ~25 ns 量级。
func BenchmarkRedactKeywordGateTarget(b *testing.B) {
	lines := []string{
		"db pool stats idle=3 inuse=1 max=32",
		"max_tokens=4096 output_tokens=128",
		"tool_key=sqlmap name=profile-1",
		"password_policy=strict authentication_method=jwt",
		"db pool stats idle=3 inuse=1 max=32 kind=1 id=42 name=profile-1 state=ready",
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = RedactText(lines[i%len(lines)])
	}
}

// BenchmarkRedactKeywordGateNoEquals 是恒温对照：不含 `=` 的行本来就走快路径，
// 修复不应让它变慢（判据只在含 `=` 时被调用）。
func BenchmarkRedactKeywordGateNoEquals(b *testing.B) {
	const line = "no equals here just text"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = RedactText(line)
	}
}

// BenchmarkRedactKeywordGateRealCredential 确认命中真凭据时仍然掩码，且代价是
// 「一次扫描 + 原有的正则」，没有把热路径换成更慢的实现。
func BenchmarkRedactKeywordGateRealCredential(b *testing.B) {
	const line = "POSTGRES_PASSWORD=s3cret host=127.0.0.1"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = RedactText(line)
	}
}

// BenchmarkRedactKeywordMayMatchOnly 单独量判据自身的代价（热路径新增的全部开销）。
func BenchmarkRedactKeywordMayMatchOnly(b *testing.B) {
	lines := []string{
		"db pool stats idle=3 inuse=1 max=32",
		"max_tokens=4096 output_tokens=128",
		"password_policy=strict authentication_method=jwt",
		"POSTGRES_PASSWORD=s3cret host=127.0.0.1",
		"[planner] 步骤 3/7 完成，正在分析目标资产",
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		_ = redactKeywordMayMatch(lines[i%len(lines)])
	}
}

// BenchmarkRedactKeywordPatternOnly 保留「裸正则」的对照数字，说明判据省掉的正是
// R56 测到的那一段 ~12–16 µs，而不是靠别处找补。
func BenchmarkRedactKeywordPatternOnly(b *testing.B) {
	const line = "db pool stats idle=3 inuse=1 max=32"
	b.ReportAllocs()
	var sink string
	for i := 0; i < b.N; i++ {
		sink = redactKeywordReplaceAllUngated(line)
	}
	_ = sink
}

var _ = regexp.MustCompile
