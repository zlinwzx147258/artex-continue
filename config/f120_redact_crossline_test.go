package config

import (
	"strings"
	"testing"
)

// [F120] 跨行 `=` 分隔的回归钉子。
//
// 为什么需要这个文件：R66 提出把 `\s*=\s*` 收紧成 `[ \t]*=[ \t]*` 来修长行成本，
// 而 `\s`（Go 里是 [\t\n\f\r ]）在改后不再覆盖 `\n` / `\r` / `\f`。F120 实测：
// 改后 `password\n=s3cret`、`password\r\n=s3cret`、`PASSWORD\n=s3cret`、
// `api_key\n=s3cret` 等 8 个形态**全部变成明文泄漏**，而当时 config 包 48 个测试
// **一个都没失败**——即整套测试对「键名与 `=` 之间夹换行」这一形态没有任何覆盖。
// 后来者若再次尝试收紧分隔符类，这个文件必须先响。
//
// 语义判定（F120）：这些形态**应当**被掩码，`[ \t]` 方案是**削弱**而非等价改写。
// `password = s3cret` 里的空白是分隔符而非值的一部分，而生产日志里
// `Write {"content":"…\n…"}` 这类行会把键值对折行写出来；一旦漏掩，凭据就是
// 日志里的明文。R46/R55/F83/F97 全部走「宁可多掩」的方向，收紧方向与之相反。
func TestF120RedactKeywordCrossLineEquals(t *testing.T) {
	const secret = "F120-SECRET-VALUE"
	// 键名与 `=` 之间夹各种空白（含跨行），值侧同样。
	forms := []string{
		"password\n=" + secret,
		"password\r\n=" + secret,
		"password\r=" + secret,
		"password\f=" + secret,
		"password \n =" + secret,
		"PASSWORD\n=" + secret,
		"api_key\n=" + secret,
		"postgres_password\n=" + secret,
		"password\n=\n" + secret,
		"password\t=\t" + secret,
		"password = " + secret,
	}
	for _, in := range forms {
		got := RedactText(in)
		if strings.Contains(got, secret) {
			t.Errorf("跨行 `=` 形态泄漏明文：RedactText(%q) = %q", in, got)
		}
		if !strings.Contains(got, RedactedMask) {
			t.Errorf("跨行 `=` 形态未产生掩码：RedactText(%q) = %q", in, got)
		}
	}

	// 真实生产形态：同一条日志里 `host=x\npassword=s3cret` 必须掩，且 `host=x` 不能被动。
	for _, in := range []string{"host=x\npassword=" + secret, "[db]\npassword=" + secret} {
		got := RedactText(in)
		if strings.Contains(got, secret) {
			t.Errorf("换行分隔的 k=v 泄漏：RedactText(%q) = %q", in, got)
		}
		if !strings.HasPrefix(got, strings.SplitN(in, "\n", 2)[0]) {
			t.Errorf("掩码改动了 `=` 之前的内容：RedactText(%q) = %q", in, got)
		}
	}

	// 幂等：掩码后再跑一遍不得变化。
	for _, in := range forms {
		once := RedactText(in)
		if twice := RedactText(once); twice != once {
			t.Errorf("不幂等：in=%q once=%q twice=%q", in, once, twice)
		}
	}
}
