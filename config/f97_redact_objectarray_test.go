package config

import (
	"strings"
	"testing"
)

// F97 · R55 §2.2(b) 复核：**报告的机制不成立**。
//
// R55 原文：「敏感键下的对象数组不被 maskAll —— `{"tokens":[{"v":"SECRET"}]}`、
// `{"provider":{"tokens":[{"access":"SECRET"}]}}` 泄漏（字符串数组正常）」。
//
// 本组在改前实测（对照矩阵见 TestF97RedactObjectArrayControlMatrix）：
//   - 「敏感键 + 对象元素数组」**从来就被整棵掩码**：redactAny 在敏感键上于下钻**之前**
//     直接 return maskAll(v)，而 maskAll 对 map 与 []any 都递归、其余类型返回掩码。
//     所以「补 maskAll」这个修法是**空操作**，本组实测确认后**没有**按该描述改代码
//     （见 config.go 里 redactAny 的复核注释）。
//   - R55 举的 `tokens` / `api_keys` 之所以漏，根因是**键名判定**：normalizeKey 后
//     "tokens"/"apikeys"，既不在 redactExactKeyNames，也不匹配 redactKeySuffixes
//     （"token"/"apikey" 带 s 结尾匹配不上）—— 即「复数凭据名」这一整类，
//     与「数组里装的是对象还是字符串」无关。
//
// 处置：
//   - `api_keys` / `passwords` / `private_keys` 这类**复数凭据名**是真实缺口，
//     已补进 redactKeySuffixes（修复后 `{"api_keys":[{"v":…}]}` 被掩码）；
//   - `tokens` **保持 benign**：它是 token 计数（TaskTotalDTO.Tokens、
//     db/task_archives.go 的 stats["tokens"]），既有断言 TestSensitiveKeyPrecision
//     明确要求它不敏感。把它打成敏感会把用量统计从日志里抹掉 —— R55 的这个例子
//     属于「测试断言本身」，不是可修的安全缺口。
func TestF97RedactObjectArrayControlMatrix(t *testing.T) {
	cases := []struct {
		name     string
		in       string
		location string
	}{
		// R55 报告为「泄漏」的两条：字符串数组**也**同样跳过，说明根因在键名而非数组元素类型。
		// 断言按「机制」（键名判定）而不是按「应该掩码」写：`tokens` 是有意 benign 的
		// 计数键，它的对象/字符串数组两种形态都必须**同样**不掩码 —— 这正是反证
		// 「与数组元素类型无关」的证据。
		{"R55 例1（对象元素）", `{"tokens":[{"v":"SEC"}]}`, "不掩码"},
		{"R55 例2（对象元素）", `{"provider":{"tokens":[{"access":"SEC"}]}}`, "不掩码"},
		{"R55 例1（字符串元素）", `{"tokens":["SEC"]}`, "同样不掩码 → 与元素类型无关"},
		{"R55 例2（字符串元素）", `{"provider":{"tokens":["SEC"]}}`, "同样不掩码 → 与元素类型无关"},
	}
	for _, c := range cases {
		got := RedactJSON([]byte(c.in))
		if got != c.in {
			t.Errorf("%s: 期望 %q 逐字节不变（%s），实际 %q", c.name, c.in, c.location, got)
		}
	}

	// 反证：**同一个键名**改成敏感的单数形态时，对象数组立刻被整棵掩码 ——
	// 这就是「maskAll 路径本来就是对的」的直接证据（R55 建议的修法会是空操作）。
	alreadyMasked := []struct{ in, want string }{
		{`{"token":[{"v":"SEC"}]}`, `{"token":[{"v":"****"}]}`},
		{`{"provider":{"token":[{"access":"SEC"}]}}`, `{"provider":{"token":[{"access":"****"}]}}`},
		{`{"credentials":[{"v":"SEC"}]}`, `{"credentials":[{"v":"****"}]}`},
		{`{"secrets":[{"v":"SEC"}]}`, `{"secrets":[{"v":"****"}]}`},
		{`{"api_key":{"value":"SEC"}}`, `{"api_key":{"value":"****"}}`},
	}
	for _, c := range alreadyMasked {
		if got := RedactJSON([]byte(c.in)); got != c.want {
			t.Errorf("敏感键下的对象数组本应被 maskAll 整棵掩码: %s -> %s（期望 %s）", c.in, got, c.want)
		}
	}
}

// TestF97RedactPluralCredentialNames 钉住本组真正修的缺口：复数凭据名。
//
// 而这些名字在**结构路径**上本来就是漏的（R55 §8 未验证项 3 提到的形态），
// 所以这里同时断言 RedactJSON（结构路径）与 RedactText（文本路径）。
func TestF97RedactPluralCredentialNames(t *testing.T) {
	const secret = "F97-PLURAL-SECRET"
	// 修复前：三条全部原样输出（`api_keys` 是 R55 实测泄漏的例子）。
	cases := []struct {
		in   string
		want string
	}{
		{`{"api_keys":[{"v":"` + secret + `"}]}`, `{"api_keys":[{"v":"****"}]}`},
		{`{"provider":{"api_keys":[{"access":"` + secret + `"}]}}`, `{"provider":{"api_keys":[{"access":"****"}]}}`},
		{`{"passwords":["` + secret + `"]}`, `{"passwords":["****"]}`},
		{`{"private_keys":[{"pem":"` + secret + `"}]}`, `{"private_keys":[{"pem":"****"}]}`},
		{`{"app_secrets":["` + secret + `"]}`, `{"app_secrets":["****"]}`},
	}
	for _, c := range cases {
		got := RedactJSON([]byte(c.in))
		if strings.Contains(got, secret) {
			t.Errorf("复数凭据名未掩码: %s -> %s", c.in, got)
		}
		if got != c.want {
			t.Errorf("期望 %s，实际 %s", c.want, got)
		}
	}

	// 反向：复数形态**不**能把计数类键名卷进来（这是当初不写「通用去复数」的原因）。
	unchanged := []string{
		`{"tokens":[{"calls":3,"input_tokens":9}]}`,
		`{"items":[{"v":"keep"}]}`,
		`{"list":[{"a":"keep","b":1}]}`,
		`{"data":[{"note":"step 3/7"}]}`,
		`{"headers":{"Accept":["application/json"]}}`,
	}
	for _, in := range unchanged {
		if got := RedactJSON([]byte(in)); got != in {
			t.Errorf("非凭据复数键被误伤: %s -> %s", in, got)
		}
	}

	// 文本路径同样要认得复数凭据名（裸日志行形态）。
	for _, in := range []string{
		"api_keys=" + secret,
		"passwords=" + secret,
		"private_keys=" + secret,
	} {
		if got := RedactText(in); strings.Contains(got, secret) {
			t.Errorf("文本路径复数凭据名仍泄漏: %q -> %q", in, got)
		}
	}
	// 而计数类键名在文本路径上必须逐字不变。
	for _, in := range []string{"tokens=[]", "max_tokens=4096", "output_tokens=12", "token_profiles=[]"} {
		if got := RedactText(in); got != in {
			t.Errorf("计数类键名被误伤: %q -> %q", in, got)
		}
	}
}
