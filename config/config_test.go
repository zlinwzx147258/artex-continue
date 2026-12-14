package config

import (
	"bytes"
	"fmt"
	"log"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestPostgresDSNPrecedence(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	os.WriteFile(cfgPath, []byte(`{"database":{"host":"10.1.2.3","port":6000,"user":"u","password":"p","dbname":"d","sslmode":"require"}}`), 0o644)
	t.Setenv("ARTEX_CONFIG", cfgPath)

	// no env DSN → built from config file fields
	t.Setenv("ARTEX_PG_DSN", "")
	got, _, err := PostgresDSN()
	want := "postgres://u:p@10.1.2.3:6000/d?sslmode=require"
	if err != nil || got != want {
		t.Fatalf("from file: got %q err %v want %q", got, err, want)
	}

	// env wins over config file
	t.Setenv("ARTEX_PG_DSN", "postgres://envwins/x")
	if got, _, err := PostgresDSN(); err != nil || got != "postgres://envwins/x" {
		t.Fatalf("env should win, got %q err %v", got, err)
	}

	// no env, no file → error (no built-in default)
	t.Setenv("ARTEX_PG_DSN", "")
	t.Setenv("ARTEX_CONFIG", filepath.Join(dir, "nope.json"))
	if got, _, err := PostgresDSN(); err == nil {
		t.Fatalf("missing config should error, got %q", got)
	}

	// full dsn in config file is used verbatim
	os.WriteFile(cfgPath, []byte(`{"database":{"dsn":"postgres://full/dsn"}}`), 0o644)
	t.Setenv("ARTEX_CONFIG", cfgPath)
	if got, _, err := PostgresDSN(); err != nil || got != "postgres://full/dsn" {
		t.Fatalf("file dsn verbatim, got %q err %v", got, err)
	}
}

// TestRedactMasksEveryDSNShape 盯住脱敏的两个历史泄露路径：url.Parse 失败时原样
// 返回整个 DSN，以及 libpq 的 `key=value` 形式（url.Parse 把它当成没有 userinfo
// 的相对路径，于是 password= 明文留在日志里）。
func TestRedactMasksEveryDSNShape(t *testing.T) {
	const pw = "s3cret-pw"
	cases := []struct {
		name string
		in   string
		// mustNotContain 留空表示只断言"输出稳定"，用于不应被改动的输入。
		mustNotContain string
		mustContain    string
	}{
		{"url 形式", "postgres://artex:" + pw + "@127.0.0.1:5432/db?sslmode=disable", pw, "postgres://artex:" + RedactedMask + "@"},
		{"libpq 形式", "host=db user=u password=" + pw + " dbname=x", pw, "password=" + RedactedMask},
		{"libpq 带引号", "host=db password='" + pw + "'", pw, "password=" + RedactedMask},
		{"query 参数", "postgres://h/db?password=" + pw, pw, "password=" + RedactedMask},
		{"嵌套在 options 里", "postgres://h/db?options=-c password=" + pw, pw, "password=" + RedactedMask},
		{"解析失败兜底", "this is not a url %%% password=" + pw, pw, "password=" + RedactedMask},
		{"非敏感 query 保留", "postgres://u@h:5432/db?sslmode=require&application_name=artex", "", "application_name=artex"},
		{"空串", "", "", ""},
	}
	for _, c := range cases {
		got := Redact(c.in)
		if c.mustNotContain != "" && strings.Contains(got, c.mustNotContain) {
			t.Errorf("%s: Redact(%q) = %q，仍含明文凭据", c.name, c.in, got)
		}
		if c.mustContain != "" && !strings.Contains(got, c.mustContain) {
			t.Errorf("%s: Redact(%q) = %q，期望含 %q", c.name, c.in, got, c.mustContain)
		}
	}
}

// TestSensitiveKeyPrecision 同时钉住两个方向：该打码的要打码（含大小写/分隔符
// 变体与 password_hash），不该打码的不能误伤（password_policy、token 计数、
// 作为普通标识的 key）。误伤会把日志里最有用的诊断信息抹掉，所以两个方向都要断言。
func TestSensitiveKeyPrecision(t *testing.T) {
	sensitive := []string{
		"password", "PASSWORD", "passwd", "pwd", "password_hash", "Password-Hash",
		"api_key", "API-KEY", "apiKey", "x-api-key", "apikey", "key", "keys",
		"authorization", "Authorization", "auth", "cookie", "set-cookie",
		"token", "access_token", "refresh_token", "client_secret", "secret",
		"credentials", "credential", "dsn", "jwt", "private_key", "proxy",
	}
	for _, k := range sensitive {
		if !sensitiveKey(k) {
			t.Errorf("sensitiveKey(%q) = false，该键必须脱敏", k)
		}
	}
	// 非敏感：注意 tool_key / agent_key / bypass / compass 里的 "key" 不能被子串
	// 规则误伤；nkey 是 companies.nkey（公司名的归一化形式），也不是凭据。
	benign := []string{
		"password_policy", "output_tokens", "max_tokens", "input_tokens",
		"token_profiles", "tokens", "tool_key", "agent_key", "snapshot_key",
		"bypass", "compass", "nkey", "name", "model", "sslmode", "host", "user",
	}
	for _, k := range benign {
		if sensitiveKey(k) {
			t.Errorf("sensitiveKey(%q) = true，非敏感键被误伤", k)
		}
	}
}

// TestRedactTextHeaderShapes 盯住 R10 实测的第三类漏网：脱敏只认 `name=value`，
// 而日志里直接把 HTTP 头打出来的行是 `name: value`，于是 Authorization /
// Set-Cookie / proxy-authorization 全都原样进 server_logs 与 /logs 页面。
//
// 每个 case 同时断言两件事：敏感值必须消失，非敏感的其余部分必须**逐字保留**
// （否则排障时看不出这行是什么）。
func TestRedactTextHeaderShapes(t *testing.T) {
	const secret = "sk-live-DEADBEEF"
	cases := []struct {
		name       string
		in         string
		mustMask   string // 必须消失的明文凭据
		mustKeep   string // 必须原样保留的非敏感片段
		wantAbsent []string
	}{
		{
			name:     "Authorization Bearer",
			in:       "[llm] 请求头 Authorization: Bearer " + secret,
			mustMask: secret, mustKeep: "Authorization:",
		},
		{
			name:     "小写 authorization 与额外空白",
			in:       "authorization:    bearer " + secret,
			mustMask: secret, mustKeep: "authorization:",
		},
		{
			name:     "x-api-key",
			in:       "[mcp] 探测失败 x-api-key: " + secret + " (status 401)",
			mustMask: secret, mustKeep: "(status 401)",
		},
		{
			name:     "Set-Cookie",
			in:       "[auth] 登录响应 Set-Cookie: session=" + secret + "; HttpOnly; Path=/",
			mustMask: secret, mustKeep: "Path=/",
		},
		{
			name:     "proxy-authorization Basic",
			in:       "proxy-authorization: Basic " + secret,
			mustMask: secret, mustKeep: "proxy-authorization:",
		},
		{
			name:     "Cookie",
			in:       "Cookie: artex_token=" + secret,
			mustMask: secret, mustKeep: "Cookie:",
		},
		{
			// value 必须止步于下一个头，否则一个 Authorization 会吃掉整行。
			name:     "多头上限一到下一个头",
			in:       "Authorization: Bearer " + secret + ", User-Agent: artex-enrich/1.0",
			mustMask: secret, mustKeep: "User-Agent: artex-enrich/1.0",
		},
		{
			// tag 紧跟头名（无空格）也是真实形态：`[llm]Authorization: …`。
			name:     "tag 紧跟头名",
			in:       "[llm]Authorization: Bearer " + secret,
			mustMask: secret, mustKeep: "[llm]Authorization:",
		},
		{
			// 调试输出把整段请求头塞进方括号。
			name:     "方括号包裹的头",
			in:       "headers=[Authorization: Bearer " + secret + "]",
			mustMask: secret, mustKeep: "Authorization:",
		},
		{
			name:     "多段 Cookie 的凭据在中间段",
			in:       "Cookie: a=1; sessionid=" + secret + "; b=2",
			mustMask: secret, mustKeep: "Cookie:",
		},
	}
	for _, c := range cases {
		got := Redact(c.in)
		if strings.Contains(got, c.mustMask) {
			t.Errorf("%s: Redact(%q) = %q，凭据仍为明文", c.name, c.in, got)
		}
		if !strings.Contains(got, c.mustKeep) {
			t.Errorf("%s: Redact(%q) = %q，丢了非敏感片段 %q", c.name, c.in, got, c.mustKeep)
		}
	}
}

// TestRedactTextNotOverMasking 是「不误伤」的反向断言。脱敏跑在日志热路径上并且
// 对**全部**捕获日志生效，一旦规则过宽就会把日志里最有价值的信息打掉，所以每种
// 形态都固定住一个必须逐字不变的行。
func TestRedactTextNotOverMasking(t *testing.T) {
	unchanged := []string{
		// 普通日志行：既没有 `=` 也没有 `:`，必须零改动。
		"[planner] 步骤 3/7 完成",
		// 有 `:` 但不是敏感头名 —— 全量 `name: value` 掩码会毁掉这一整类日志。
		"[db] 连接池 stats: idle=3 inuse=1",
		"时间戳 2026-11-13 10:44:21 状态: 完成",
		"[agent] model: gpt-4o-mini",
		"[planner] 目标: example.com",
		// `= ` 形态保留：非敏感键名。
		"max_tokens=4096 output_tokens=128",
		"tool_key=sqlmap name=profile-1",
		"authentication_method=jwt",
		"password_policy=strict",
		// `key: value` 里 key 是普通英文词，不能因为出现了冒号就被掩。
		"[planner] note: 需要确认 scope",
		// tag 后跟普通 `name: value`：`]` 现在算边界，但这一行不该被改动。
		"[enrich] 队列已满，丢弃任务 kind=1 id=42",
		"[db] stats: idle=3 inuse=1",
	}
	for _, in := range unchanged {
		if got := Redact(in); got != in {
			t.Errorf("Redact(%q) = %q，非敏感文本被改动", in, got)
		}
	}
}

// TestSensitiveKeyR10Leaks 固定 R10 实测漏网的键名。这些是「配置/请求里真实存在、
// 但精确表和后缀表都没覆盖」的名字，其中 *pass 那组是最有价值的一类（库口令、
// 邮箱口令、root 口令都会以这种键名出现在配置回显里）。
func TestSensitiveKeyR10Leaks(t *testing.T) {
	sensitive := []string{
		"bearer", "Bearer", "BEARER",
		"jwt_key", "jwt-key", "jwtKey", "JWT_KEY", "signing_jwt_key",
		"smtp_pass", "mysql_pwd", "root_pass", "user_pass", "db_pass",
		"passphrase", "ssh_passphrase", "key_passphrase",
		"authentication",
	}
	for _, k := range sensitive {
		if !sensitiveKey(k) {
			t.Errorf("sensitiveKey(%q) = false，该键必须脱敏（R10 实测漏网）", k)
		}
	}
	// 反向：`*pass` 后缀是最容易过宽的一条，普通英文词必须被例外表挡住。
	benign := []string{
		"bypass", "BYPASS", "compass", "surpass", "no_bypass", "asset_compass",
		"authentication_method", "smtp_server", "mysql_host", "root_user",
		"user_name", "jwt_algorithm", "jwt_issuer", "jwt_expiry",
	}
	for _, k := range benign {
		if sensitiveKey(k) {
			t.Errorf("sensitiveKey(%q) = true，非敏感键被误伤", k)
		}
	}
}

// TestRedactTextKeywordBearerValue 覆盖 `name=Bearer xxx` 这个形态：关键字正则的
// 普通 value 分支只吃非空白字符，会把 `Bearer` 掩掉而把真正的 token 留在后面。
func TestRedactTextKeywordBearerValue(t *testing.T) {
	cases := []struct {
		in       string
		mustGone string
		mustKeep string
	}{
		{"Authorization=Bearer sk-secret-1", "sk-secret-1", "Authorization="},
		{"authorization=Basic dXNlcjpwdw==", "dXNlcjpwdw==", "authorization="},
		{"access_token=Bearer sk-secret-2&scope=read", "sk-secret-2", "scope=read"},
	}
	for _, c := range cases {
		got := Redact(c.in)
		if strings.Contains(got, c.mustGone) {
			t.Errorf("Redact(%q) = %q，仍含 %q", c.in, got, c.mustGone)
		}
		if !strings.Contains(got, c.mustKeep) {
			t.Errorf("Redact(%q) = %q，期望保留 %q", c.in, got, c.mustKeep)
		}
	}
}

// BenchmarkRedactTextLogLines 量化脱敏加在日志热路径（233 处 log.Printf，
// logSink.Write 每行都要过一遍）上的代价。目的是有数字支撑「廉价」这一判断，
// 而不是靠感觉：绝大多数日志行不含 `=`/`:` 之外的敏感形态，只走两次字节扫描。
func BenchmarkRedactTextLogLines(b *testing.B) {
	lines := []string{
		"[planner] 步骤 3/7 完成",
		"[db] 连接池 stats: idle=3 inuse=1",
		"[agent] model: gpt-4o-mini",
		"[llm] 请求失败 (dsn=postgres://artex:s3cret@127.0.0.1:5432/x)",
		"[http] Authorization: Bearer sk-live-abcdef",
	}
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		Redact(lines[i%len(lines)])
	}
}

// BenchmarkRedactTextPlainLine 是热路径的主导情形：一行不含任何凭据形态的普通
// 日志，应当只付出扫描成本。
func BenchmarkRedactTextPlainLine(b *testing.B) {
	const line = "[planner] 步骤 3/7 完成，正在分析目标资产"
	b.ReportAllocs()
	for i := 0; i < b.N; i++ {
		Redact(line)
	}
}

// TestRedactTextKeywordBoundaryClasses 锁住 R46 P1：redactKeywordRe 的边界类漏了
// `]` `'` `"` `<` `%` `+`，于是 URL 编码 / 引号 / 方括号里的 `password=` 完全逃过
// 脱敏 —— 而注释恰恰以 `?options=-c password=x` 作为这条规则存在的理由，编码后的
// 形态（`-c%20password=`、`-c+password=`）反而是最容易出现在日志里的一种。
//
// 每个 case 同时断言 Redact 与 RedactText：server/logsink.go 与 server.go 的日志行
// 走后者、DSN/错误串走前者，两条路径此前是**一起漏**的，只修一条会留下缺口。
// 另外断言幂等：logsink 对实时行与历史行各跑一次，非幂等会把已经掩好的行改成别的样子。
func TestRedactTextKeywordBoundaryClasses(t *testing.T) {
	const secret = "s3cret-pw"
	cases := []struct {
		name string
		in   string
	}{
		{"URL 编码的 libpq 选项 %20（注释点名的场景）", "postgres://u@h/db?options=-c%20password=" + secret},
		{"URL 里的 + 当空格", "?options=-c+password=" + secret},
		{"方括号紧跟键名", "[/api]password=" + secret},
		{"单引号包裹", "'password=" + secret + "'"},
		{"双引号包裹", `"password=` + secret + `"`},
		{"尖括号包裹", "<password=" + secret + ">"},
		// 原有的边界必须继续工作（防止改边界类时把老形态改坏）。
		{"空格边界（原行为）", "options=-c password=" + secret},
		{"& 边界（原行为）", "a=1&password=" + secret},
		// 引号紧贴键名的 JSON 形态：走 redactJSONKVText，不能因为边界变宽而改变结论。
		{"JSON 里的引号键", `{"p":"x","password":"` + secret + `"}`},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			got := Redact(c.in)
			if strings.Contains(got, secret) {
				t.Errorf("Redact(%q) = %q，凭据仍为明文（边界类遗漏）", c.in, got)
			}
			gotText := RedactText(c.in)
			if strings.Contains(gotText, secret) {
				t.Errorf("RedactText(%q) = %q，凭据仍为明文（边界类遗漏）", c.in, gotText)
			}
			// 幂等：掩码结果再跑一遍必须不变。
			if again := Redact(got); again != got {
				t.Errorf("非幂等: in=%q once=%q twice=%q", c.in, got, again)
			}
		})
	}
}

// TestRedactTextBoundaryWideningNoOverMasking 是上一条的反向约束：边界类新增了
// `]` `'` `"` `<` `%` `+`，必须证明这些字符**没有**把普通文本卷进掩码。
// R46 记录的误伤基线是 12/12 为 0，这里再补上「含新增边界字符但不含敏感键名」的
// 真实日志形态（百分数、加号算式、HTML 标签、小于号比较、URL 编码的非敏感查询）。
func TestRedactTextBoundaryWideningNoOverMasking(t *testing.T) {
	unchanged := []string{
		"[agent] 进度 50% 完成",
		"价格 100% 折扣，已下载 3/7",
		"a+b=c",
		"elapsed=1.5s rate=40%",
		"query=a%20b%20c",
		"n < 5 and m > 3",
		"<div>x</div>",
		"model=gpt-4o<thinking>",
		"scope=[example.com]",
		"note: 'quoted note'",
		`[llm] 提示: it's fine`,
		"kind=1&id=42",
		"assets: domain=3 ip=5",
		// 敏感键的**非敏感近亲**：后缀规则不该被更宽的边界带偏。
		"password_policy=strict",
		"authentication_method=jwt",
		"max_tokens=4096 output_tokens=128",
		"tool_key=sqlmap",
	}
	for _, in := range unchanged {
		if got := Redact(in); got != in {
			t.Errorf("Redact(%q) = %q，非敏感文本被改动", in, got)
		}
		if got := RedactText(in); got != in {
			t.Errorf("RedactText(%q) = %q，非敏感文本被改动", in, got)
		}
	}
}

// TestRedactTextIsIdempotent 保证重复脱敏稳定：logsink 会对实时行和历史行各跑一次
// （历史行可能已经被旧版本掩过），幂等才不会有二次改动。
func TestRedactTextIsIdempotent(t *testing.T) {
	inputs := []string{
		"Authorization: Bearer sk-a",
		"host=db password=s3cret dbname=x",
		"postgres://u:pw@h:5432/db?sslmode=disable",
		`{"api_key":"sk-1","model":"m"}`,
		"[planner] 步骤 3/7 完成",
		"max_tokens=4096",
	}
	for _, in := range inputs {
		once := Redact(in)
		if twice := Redact(once); twice != once {
			t.Errorf("Redact 非幂等: in=%q once=%q twice=%q", in, once, twice)
		}
	}
}

// 数组里的对象、以及值本身是一段 DSN / query 串。
// TestRedactValueRecursesNested 覆盖"结构嵌套时脱敏不到"的路径：map 套 map、
// 数组里的对象、以及值本身是一段 DSN / query 串。
func TestRedactValueRecursesNested(t *testing.T) {
	in := map[string]any{
		"name":            "profile-1",
		"api_key":         "sk-live-123",
		"password_hash":   "$2y$hash",
		"password_policy": map[string]any{"min_len": 12},
		"output_tokens":   4096,
		"tool_key":        "sqlmap",
		"db":              map[string]any{"dsn": "postgres://u:nested-pw@h/db"},
		"credentials":     []any{map[string]any{"user": "a", "pass": "topsecret"}},
		"headers": map[string]any{
			"Authorization": "Bearer abcdef", "Cookie": "sid=1",
			"X-Api-Key": "k3", "Accept": "application/json",
		},
		"nested":          []any{map[string]any{"secret": "deep"}},
		"list_of_secrets": []any{"s1", "s2"},
		"query":           "sslmode=disable&password=fromquery&application_name=x",
	}
	out := RedactValue("", in).(map[string]any)

	if out["api_key"] != RedactedMask || out["password_hash"] != RedactedMask {
		t.Errorf("顶层凭据未脱敏: api_key=%v password_hash=%v", out["api_key"], out["password_hash"])
	}
	if out["password_policy"].(map[string]any)["min_len"] != 12 {
		t.Errorf("password_policy 被误伤: %#v", out["password_policy"])
	}
	if out["output_tokens"] != 4096 || out["tool_key"] != "sqlmap" || out["name"] != "profile-1" {
		t.Errorf("非敏感字段被改动: %#v", out)
	}
	dsn := out["db"].(map[string]any)["dsn"].(string)
	if strings.Contains(dsn, "nested-pw") {
		t.Errorf("嵌套 dsn 泄露: %q", dsn)
	}
	if out["credentials"].([]any)[0].(map[string]any)["pass"] != RedactedMask {
		t.Errorf("数组内对象未脱敏: %#v", out["credentials"])
	}
	h := out["headers"].(map[string]any)
	if h["Authorization"] != RedactedMask || h["Cookie"] != RedactedMask || h["X-Api-Key"] != RedactedMask {
		t.Errorf("请求头未脱敏: %#v", h)
	}
	if h["Accept"] != "application/json" {
		t.Errorf("Accept 被误伤: %v", h["Accept"])
	}
	if out["nested"].([]any)[0].(map[string]any)["secret"] != RedactedMask {
		t.Errorf("嵌套 secret 未脱敏")
	}
	if out["list_of_secrets"].([]any)[0] != RedactedMask {
		t.Errorf("数组未继承外层键名: %#v", out["list_of_secrets"])
	}
	if out["query"] != "sslmode=disable&password="+RedactedMask+"&application_name=x" {
		t.Errorf("字符串内 query 未脱敏: %v", out["query"])
	}
	// 原值必须保持不变（RedactValue 只做展示用副本）。
	if in["list_of_secrets"].([]any)[0] != "s1" {
		t.Errorf("RedactValue 修改了入参")
	}
}

// TestRedactJSON 覆盖整段 JSON 响应体的脱敏，含非法/截断 JSON 的兜底路径。
func TestRedactJSON(t *testing.T) {
	raw := []byte(`{"profile":{"api_key":"sk-1","proxy":"http://u:pw@127.0.0.1:8080","model":"m"},"items":[{"secret":"s"},{"note":"ok"}]}`)
	got := RedactJSON(raw)
	for _, leaked := range []string{"sk-1", `"s"`, ":pw@"} {
		if strings.Contains(got, leaked) {
			t.Errorf("RedactJSON(%s) = %s，泄露 %q", raw, got, leaked)
		}
	}
	if !strings.Contains(got, `"model":"m"`) || !strings.Contains(got, "ok") {
		t.Errorf("非敏感字段丢失: %s", got)
	}
	// 截断的 JSON 不能因为解析失败就原样吐出。
	if truncated := RedactJSON([]byte(`{"api_key":"sk-2"`)); strings.Contains(truncated, "sk-2") {
		t.Errorf("非法 JSON 兜底泄露: %s", truncated)
	}
}

// TestLoadReportsBrokenConfigOnce 钉住「配置文件存在但解析失败」这条路径必须发声。
//
// 原先 Load 把 json.Unmarshal 的错误整个丢掉，于是坏配置文件与「文件不存在」在
// 调用方眼里完全一样：PostgresDSN 会报「请创建该配置文件」——把一个**存在但写坏**
// 的文件说成不存在，用户照着提示去创建文件，问题照旧。这里同时钉住两点：
//   - 坏配置必须产出一次明确的告警（而不是无声地用零值继续）；
//   - 告警按路径只发一次，因为 Load 在热路径上被反复调用（SkillDir 每次都读）。
func TestLoadReportsBrokenConfigOnce(t *testing.T) {
	dir := t.TempDir()
	cfgPath := filepath.Join(dir, "config.json")
	// 少了右花括号：语法坏，但文件确实存在。
	if err := os.WriteFile(cfgPath, []byte(`{"database":{"port":5432`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARTEX_CONFIG", cfgPath)

	var buf bytes.Buffer
	prev := log.Writer()
	prevFlags := log.Flags()
	log.SetOutput(&buf)
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(prev)
		log.SetFlags(prevFlags)
	})

	// 多次 Load 必须仍然返回零值（调用方依赖该契约），且只告警一次。
	for i := 0; i < 3; i++ {
		if got := Load(); got.Database.Port != 0 || got.SkillDir != "" {
			t.Fatalf("第 %d 次 Load: 坏配置应退化为零值，实际 %+v", i, got)
		}
	}
	out := buf.String()
	if !strings.Contains(out, "解析失败") {
		t.Fatalf("坏配置没有产出任何告警: %q", out)
	}
	if n := strings.Count(out, "解析失败"); n != 1 {
		t.Fatalf("告警应只发一次（Load 在热路径上被反复调用），实际 %d 次: %q", n, out)
	}

	// 环境变量 DSN 存在时启动仍能成功，但告警不能因此消失：PostgresDSN 走的是
	// 环境变量分支，而 SkillDir 仍会读文件。这里再确认坏文件被读时还会报（换路径
	// 后去重表按路径区分）。
	other := filepath.Join(dir, "config2.json")
	if err := os.WriteFile(other, []byte(`nonsense`), 0o644); err != nil {
		t.Fatal(err)
	}
	t.Setenv("ARTEX_CONFIG", other)
	buf.Reset()
	_ = Load()
	if !strings.Contains(buf.String(), "解析失败") {
		t.Fatalf("换一个坏配置文件后应再次告警: %q", buf.String())
	}
}

// TestRedactValueMasksCredentialSubtrees pins the R49-confirmed leak: a credential
// key must mask its WHOLE subtree. Before the fix redactAny judged only the leaf
// key, so `{"api_key": {"value": "sk-secret"}}` came back with "value" untouched —
// i.e. the secret was logged in cleartext in the single most common config shape.
func TestRedactValueMasksCredentialSubtrees(t *testing.T) {
	cases := []struct {
		name string
		in   map[string]any
		key  string
	}{
		{name: "nested value object", in: map[string]any{"api_key": map[string]any{"value": "sk-secret"}}, key: "api_key"},
		{name: "nested deep", in: map[string]any{"token": map[string]any{"a": map[string]any{"b": "tok"}}}, key: "token"},
		{name: "list of objects", in: map[string]any{"credentials": []any{map[string]any{"user": "u", "pass": "p"}}}, key: "credentials"},
		{name: "list of strings", in: map[string]any{"secrets": []any{"s1"}}, key: "secrets"},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			out := RedactValue("", c.in).(map[string]any)
			if !noSecretLeaked(out[c.key]) {
				t.Fatalf("%s 子树未被掩码，仍有明文: %#v", c.key, out[c.key])
			}
			// Shape is preserved so a log still shows the value existed.
			if _, ok := out[c.key]; !ok {
				t.Fatalf("键 %s 丢失: %#v", c.key, out)
			}
		})
	}
	// 非凭据键的嵌套结构必须保持可读（不能因为上面的收紧而整片打掉）。
	out := RedactValue("", map[string]any{"profile": map[string]any{"model": "m", "max_tokens": 4096}}).(map[string]any)
	p := out["profile"].(map[string]any)
	if p["model"] != "m" || p["max_tokens"] != 4096 {
		t.Fatalf("非敏感嵌套结构被误伤: %#v", p)
	}
}

// noSecretLeaked reports whether the redacted value no longer carries any of the
// original literals. It walks the copy so a nested survivor is caught.
func noSecretLeaked(v any) bool {
	switch t := v.(type) {
	case string:
		return !strings.Contains(t, "secret") && !strings.Contains(t, "tok") && t != "s1" && t != "p"
	case map[string]any:
		for _, val := range t {
			if !noSecretLeaked(val) {
				return false
			}
		}
		return true
	case []any:
		for _, val := range t {
			if !noSecretLeaked(val) {
				return false
			}
		}
		return true
	}
	return true
}

// TestRedactValueDepthGuardIsFailClosed pins the second R49-confirmed defect: past
// redactAnyDepth the old code returned the subtree verbatim whenever this level's
// key was not sensitive — fail-open, the exact opposite of its own comment. A
// secret buried under 13 levels of innocuous keys ("meta") must still be masked.
func TestRedactValueDepthGuardIsFailClosed(t *testing.T) {
	if redactAnyDepth < 2 {
		t.Fatalf("redactAnyDepth=%d，测试前提不成立", redactAnyDepth)
	}
	deep := func(leafKey, leaf string) map[string]any {
		var v any = map[string]any{leafKey: leaf}
		for range redactAnyDepth + 2 {
			v = map[string]any{"meta": v} // 全部是非敏感键
		}
		return v.(map[string]any)
	}
	got := RedactValue("", deep("value", "sk-buried-dsn"))
	if strings.Contains(fmt.Sprintf("%#v", got), "sk-buried-dsn") {
		t.Fatalf("超深嵌套里的密钥未被掩码（fail-open）: %#v", got)
	}
	// 深度守卫不能把浅层正常结构也打掉：第 2 层以内必须仍可读。
	shallow := RedactValue("", map[string]any{"a": map[string]any{"b": "ok"}}).(map[string]any)
	if shallow["a"].(map[string]any)["b"] != "ok" {
		t.Fatalf("浅层结构被深度守卫误伤: %#v", shallow)
	}
}
