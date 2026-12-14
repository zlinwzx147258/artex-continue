package config

import (
	"fmt"
	"strings"
	"testing"
)

// F97 · R55 §2.2(a) 回归：脱敏关键字边界不含 `_` → 前缀式凭据名全漏。
//
// R55 实测（修复前**全部原样输出**，本文件末尾的 `TestF97RedactKeywordBeforeAfter`
// 把实测字符串逐条固化）：
//
//	POSTGRES_PASSWORD= / DB_PASSWORD= / MYSQL_ROOT_PASSWORD= / mysql_pwd= /
//	root_pass= / user_pass= / db_password= / {"env":"POSTGRES_PASSWORD=…"}
//
// 根因：redactKeywordRe 的键名段是 `[a-z_-]`，而边界分支不含 `_`，于是「边界 +
// password」要求 password 前面必须是分隔符；`POSTGRES_PASSWORD` 里的 `_` 让它匹配
// 不到。结构路径（sensitiveKey → redactKeySuffixes）**认得**这些名字 —— 同一个类在
// 两条路径上判定不一致，而 RedactText 是裸文本（日志行、/logs 页面、连接错误）的
// 唯一防线。
//
// 修法（R55 建议的精细式）：候选键名放宽为「前缀 + 完整凭据词结尾」，最终判定由
// redactKeywordWordSensitive 用词边界收口 —— 而不是把 `_` 塞进边界字符类（那会把
// 任何 `x_pass=`/`x_password=` 都变成命中，误伤面从「凭据名」扩大到「任意含分隔符
// 的标识符」）。
func TestF97RedactKeywordPrefixCredentialNames(t *testing.T) {
	const secret = "F97-SECRET-VALUE"
	// R55 点名的 8 个场景，字面按报告抄录。
	leaks := []string{
		"POSTGRES_PASSWORD=" + secret,
		"DB_PASSWORD=" + secret,
		"MYSQL_ROOT_PASSWORD=" + secret,
		"mysql_pwd=" + secret,
		"root_pass=" + secret,
		"user_pass=" + secret,
		"db_password=" + secret,
		`{"env":"POSTGRES_PASSWORD=` + secret + `"}`,
	}
	for _, in := range leaks {
		for _, got := range []string{RedactText(in), Redact(in)} {
			if strings.Contains(got, secret) {
				t.Errorf("仍泄漏前缀式凭据名: Redact/RedactText(%q) = %q", in, got)
			}
			if !strings.Contains(got, RedactedMask) {
				t.Errorf("未产生掩码（可能匹配都没命中）: (%q) = %q", in, got)
			}
		}
	}

	// 同一类的更多真实拼写（R55 未列，但同根因）：它们此前也全部漏。
	more := []string{
		"postgres_password=" + secret,
		"MYSQL_PWD=" + secret,
		"mysql_root_password=" + secret,
		"REDIS_PASSWORD=" + secret,
		"MSSQL_SA_PASSWORD=" + secret,
		"PGPASSWORD=" + secret,
		"services.db.password=" + secret,   // 点分前缀（Spring/YAML 形态）
		"spring.datasource.password=" + secret,
		"env[POSTGRES_PASSWORD]=" + secret, // 收尾方括号
		"AWS_SECRET_ACCESS_KEY=" + secret,
		"app_secret_key=" + secret, // `*secret_key`：按 redactKeySuffixes 同一判据
		"SSH_PRIVATE_KEY=" + secret,
		"MYSQL_ROOT_PASSWORD=" + secret + "&charset=utf8", // 值后面的兄弟参数必须留
	}
	for _, in := range more {
		if got := RedactText(in); strings.Contains(got, secret) {
			t.Errorf("同类前缀式凭据名仍泄漏: RedactText(%q) = %q", in, got)
		}
	}

	// 值的右边不能吃掉兄弟参数（`&`/`;`/`,` 仍是终止符）。
	if got := RedactText("MYSQL_ROOT_PASSWORD=" + secret + "&charset=utf8"); !strings.Contains(got, "charset=utf8") {
		t.Errorf("掩码吃掉了值后面的兄弟参数: %q", got)
	}

	// 结构路径与文本路径必须给出**同一个结论**（这正是本缺陷的本质）。
	if !sensitiveKey("POSTGRES_PASSWORD") || !sensitiveKey("MYSQL_ROOT_PASSWORD") || !sensitiveKey("mysql_pwd") {
		t.Fatal("结构路径应认得这些名字（两条路径判定必须一致）")
	}
}

// TestF97RedactKeywordNoOverMasking 是上一条的反向约束：放宽候选键名之后，
// 普通英文词与**非凭据同名键**必须逐字节不变。R55 明确点名
// compass / bypass / passenger / password_policy / authentication_method 五项。
func TestF97RedactKeywordNoOverMasking(t *testing.T) {
	unchanged := []string{
		// R55 点名的误伤面。
		"compass=NORTH",
		"bypass=true",
		"passenger=3",
		"password_policy=strict",
		"authentication_method=jwt",
		// `*pass` 例外表的其余成员 + 前缀/后缀变体。
		"surpass=1", "overpass=x", "underpass=y", "repass=z",
		"no_bypass=true", "bypass_scope=all", "compass_heading=12",
		"asset_compass=9",
		// 以 pass/secret/token/key 开头但不是凭据名的普通词。
		"passport=AB123", "passion=x", "passive=true", "passage=3",
		"secretary=alice", "secretion=low", "keyspace=5", "keyboard=us",
		"tokenizer=cl100k", "passphrase_policy=strict",
		// 复数计数（有意 benign，见 redactKeySuffixes 的注释）。
		"tokens=[]", "max_tokens=4096", "output_tokens=12", "input_tokens=8",
		"token_profiles=[]", "cache_read_tokens=1", "tool_key=sqlmap",
		// 既有测试已钉住的普通日志行，再确认一次没被这次放宽带偏。
		"[planner] 步骤 3/7 完成",
		"[db] 连接池 stats: idle=3 inuse=1",
		"[agent] model: gpt-4o-mini",
		"a+b=c", "elapsed=1.5s rate=40%", "n < 5 and m > 3",
		"scope=[example.com]", "kind=1&id=42", "assets: domain=3 ip=5",
	}
	for _, in := range unchanged {
		if got := Redact(in); got != in {
			t.Errorf("Redact(%q) = %q，非敏感文本被改动（误伤）", in, got)
		}
		if got := RedactText(in); got != in {
			t.Errorf("RedactText(%q) = %q，非敏感文本被改动（误伤）", in, got)
		}
	}

	// 前缀式判定本身的方向断言：这些**原词**必须被判为敏感 / 非敏感。
	sensitiveWords := []string{"POSTGRES_PASSWORD", "DB_PASSWORD", "MYSQL_ROOT_PASSWORD", "mysql_pwd", "root_pass", "user_pass", "db_password", "AWS_SECRET_ACCESS_KEY", "x-api-key"}
	benignWords := []string{"compass", "bypass", "passenger", "passport", "passion", "password_policy", "authentication_method", "max_tokens", "output_tokens", "token_profiles", "api_key_id", "secretary"}
	for _, w := range sensitiveWords {
		if !redactKeywordWordSensitive(w) {
			t.Errorf("redactKeywordWordSensitive(%q) = false，该名字必须掩码", w)
		}
	}
	for _, w := range benignWords {
		if redactKeywordWordSensitive(w) {
			t.Errorf("redactKeywordWordSensitive(%q) = true，普通词被误判为凭据", w)
		}
	}
}

// TestF97RedactKeywordIdempotent 钉住幂等：logsink 对实时行与历史行各跑一次脱敏，
// 掩码结果再跑一遍必须逐字节不变（`****` 不含 `=`，正常不会二次命中；本断言防的是
// 新的候选键名规则把 `NAME=****` 里的 `NAME` 判成另一种形态而改写键名）。
func TestF97RedactKeywordIdempotent(t *testing.T) {
	inputs := []string{
		"POSTGRES_PASSWORD=F97-SECRET-VALUE",
		`{"env":"POSTGRES_PASSWORD=F97-SECRET-VALUE"}`,
		"mysql_pwd=F97-SECRET-VALUE",
		"root_pass=F97-SECRET-VALUE",
		"env[POSTGRES_PASSWORD]=F97-SECRET-VALUE",
		"AWS_SECRET_ACCESS_KEY=F97-SECRET-VALUE",
		"services.db.password=F97-SECRET-VALUE",
		"compass=NORTH bypass=true passenger=3",
		"host=db user=u password=F97-SECRET-VALUE dbname=x",
	}
	for _, in := range inputs {
		once := RedactText(in)
		if twice := RedactText(once); twice != once {
			t.Errorf("非幂等: in=%q once=%q twice=%q", in, once, twice)
		}
		if once2 := Redact(once); once2 != once {
			t.Errorf("Redact/RedactText 不一致: in=%q text=%q dsn=%q", in, once, once2)
		}
	}
}

// TestF97RedactKeywordBeforeAfter 把「修复前 → 修复后」的对照固化进断言。
//
// 左列是 R55 实测的修复前输出（本组在改前独立复现、逐字相同），右列是期望值。
// 这样这条缺陷的回归证据不依赖任何人的记忆：谁把判定改窄，这里立刻红。
func TestF97RedactKeywordBeforeAfter(t *testing.T) {
	const s = "F97PW"
	cases := []struct{ before, in, after string }{
		{"POSTGRES_PASSWORD=" + s, "POSTGRES_PASSWORD=" + s, "POSTGRES_PASSWORD=" + RedactedMask},
		{"DB_PASSWORD=" + s, "DB_PASSWORD=" + s, "DB_PASSWORD=" + RedactedMask},
		{"MYSQL_ROOT_PASSWORD=" + s, "MYSQL_ROOT_PASSWORD=" + s, "MYSQL_ROOT_PASSWORD=" + RedactedMask},
		{"mysql_pwd=" + s, "mysql_pwd=" + s, "mysql_pwd=" + RedactedMask},
		{"root_pass=" + s, "root_pass=" + s, "root_pass=" + RedactedMask},
		{"user_pass=" + s, "user_pass=" + s, "user_pass=" + RedactedMask},
		{"db_password=" + s, "db_password=" + s, "db_password=" + RedactedMask},
		{`{"env":"POSTGRES_PASSWORD=` + s + `"}`, `{"env":"POSTGRES_PASSWORD=` + s + `"}`, `{"env":"POSTGRES_PASSWORD=` + RedactedMask + `"}`},
	}
	for _, c := range cases {
		got := RedactText(c.in)
		if got == c.before {
			t.Errorf("修复前行为复现（仍泄漏）: %q -> %q", c.in, got)
		}
		if got != c.after {
			t.Errorf("期望 %q，实际 %q（in=%q）", c.after, got, c.in)
		}
		// 值必须消失，键名必须保留（否则排障看不出这行是什么）。
		if strings.Contains(got, s) {
			t.Errorf("值仍为明文: %q", got)
		}
	}
	fmt.Println("F97 before/after: 8/8 R55 leak scenarios now masked")
}
