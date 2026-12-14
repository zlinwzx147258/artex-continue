package config

import (
	"fmt"
	"strings"
	"testing"
)

// TestF88RedactValueMasksEmbeddedSecretInChatLogShape 锁定 M-5（OCR config.go:509）。
//
// 修复前 redactEmbedded 用 redactAny 的**结构化递归深度**当闸门（depth >= 3 直接
// 返回原文），而日志最常见的形态恰好让凭据落在第 3 层：
//
//	{"messages":[{"role":"user","content":"... password=s3cret ..."}]}
//	map0 → slice1 → map2 → 值3
//
// `content` 不是敏感键名，于是里面的凭据原样进入日志与 /logs 页面。
// 修复后必须掩码（函数自身不递归，redactText 的正则已能处理嵌套 DSN）。
func TestF88RedactValueMasksEmbeddedSecretInChatLogShape(t *testing.T) {
	const (
		pw  = "s3cret-f88-pw"
		dsn = "postgres://f88user:" + pw + "@127.0.0.1:5432/f88db"
	)
	// 刻意用真实的聊天日志形态：content 处在第 3 层，且键名本身不敏感。
	in := map[string]any{
		"messages": []any{
			map[string]any{"role": "user", "content": "password=" + pw},
			map[string]any{"role": "user", "content": "taint=" + dsn},
		},
	}
	out := RedactValue("", in).(map[string]any)
	flat := fmt.Sprintf("%#v", out)
	// 只断言**凭据本身**不出现：DSN 里的用户名不是凭据（redactDSNUserinfo 只掩密码），
	// 断言用户名会在修好之后仍然失败，那是测试写错而不是代码没修。
	for _, leaked := range []string{pw, "f88user:" + pw} {
		if strings.Contains(flat, leaked) {
			t.Fatalf("第 3 层字符串里的凭据未被掩码（修复前 behavior）: leaked=%q out=%s", leaked, flat)
		}
	}
	if !strings.Contains(flat, "f88user:"+RedactedMask) {
		t.Fatalf("DSN 密码应被掩码而保留用户/主机以便排障: %s", flat)
	}
	// 结构与非敏感内容必须保留可读性（否则日志被毁掉，等于另一种回归）。
	msgs, _ := out["messages"].([]any)
	if len(msgs) != 2 {
		t.Fatalf("结构被破坏: %#v", out)
	}
	first, _ := msgs[0].(map[string]any)
	if first["role"] != "user" {
		t.Fatalf("非敏感字段被误伤: %#v", first)
	}
	if c, _ := first["content"].(string); !strings.Contains(c, "password="+RedactedMask) {
		t.Fatalf("应只替换凭据值，保留键名: %#v", first["content"])
	}
}

// TestF88RedactValueMasksDeepSubtreeUnconditionally 复核 M-5 的同一处反向问题：
// redactAny 在 depth > redactAnyDepth 时对非敏感键曾整棵子树返回原文，与
// 「mask rather than chance echoing a secret」相反。这里断言超深处仍然掩码。
func TestF88RedactValueMasksDeepSubtreeUnconditionally(t *testing.T) {
	var v any = map[string]any{"content": "password=deep-f88-secret"}
	for range redactAnyDepth + 2 {
		v = map[string]any{"meta": v}
	}
	out := RedactValue("", v)
	flat := fmt.Sprintf("%#v", out)
	if strings.Contains(flat, "deep-f88-secret") {
		t.Fatalf("超深结构的凭据未被掩码（fail-open）: %s", flat)
	}
	if !strings.Contains(flat, RedactedMask) {
		t.Fatalf("超深分支必须无条件掩码: %s", flat)
	}
	// 深度守卫不能伤到浅层正常结构。
	shallow := RedactValue("", map[string]any{"a": map[string]any{"b": "ok"}}).(map[string]any)
	if shallow["a"].(map[string]any)["b"] != "ok" {
		t.Fatalf("浅层结构被误伤: %#v", shallow)
	}
}

// TestF88RedactEmbeddedNoLongerGatedByStructuralDepth 直接钉住 redactEmbedded 的
// 契约：它只按「键名是否敏感 + 值里是否有 name=value / DSN 形状」决定。
// depth 参数已从签名里去掉 —— 保留它只会让人以为存在一个不再生效的深度闸门。
func TestF88RedactEmbeddedNoLongerGatedByStructuralDepth(t *testing.T) {
	const pw = "lvl3-pw-f88"
	got := redactEmbedded("content", "password="+pw)
	if strings.Contains(got, pw) {
		t.Fatalf("凭据仍泄露: %q", got)
	}
	if !strings.Contains(got, "password="+RedactedMask) {
		t.Fatalf("应替换成掩码: %q", got)
	}
	// 敏感键名仍然整值掩码（既有语义保持）。
	if got := redactEmbedded("api_key", "sk-f88"); got != RedactedMask {
		t.Fatalf("敏感键应整值掩码: %q", got)
	}
	// 纯文本（无 = 也无 :）保持原样，避免毁掉诊断信息。
	if got := redactEmbedded("note", "no credentials here"); got != "no credentials here" {
		t.Fatalf("普通文本被误伤: %q", got)
	}
}

// TestF88EmbeddedMaskingIndependentOfStructureDepth 从 RedactValue 侧证明「结构深度
// 不再影响内嵌文本掩码」：同一段凭据文本放在第 1 层和第 4 层都必须被掩码。
// 修复前 depth>=3 的分支会整体放过第 3 层及以下（fail-open）。
func TestF88EmbeddedMaskingIndependentOfStructureDepth(t *testing.T) {
	const pw = "same-secret-f88"
	for depth := 1; depth <= 4; depth++ {
		var v any = map[string]any{"content": "password=" + pw}
		for i := 1; i < depth; i++ {
			v = map[string]any{"wrap": v}
		}
		flat := fmt.Sprintf("%#v", RedactValue("", v))
		if strings.Contains(flat, pw) {
			t.Fatalf("结构深度 %d 处的凭据未被掩码: %s", depth, flat)
		}
		if !strings.Contains(flat, RedactedMask) {
			t.Fatalf("结构深度 %d 处应出现掩码: %s", depth, flat)
		}
	}
}
