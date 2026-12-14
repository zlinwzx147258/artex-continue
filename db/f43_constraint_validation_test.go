package db

import (
	"strings"
	"testing"
)

// TestValidateConstraintTextBounds 钉住操作约束的内容校验（F43）。
//
// 约束会被逐轮注入 planner/worker 的系统提示，长度因此是提示预算的杠杆：此前
// **新增与修改两条写入口都没有任何上限**，一段超长文本既撑爆上下文，又会把
// 「约束块」本身挤掉——恰恰是它要提供的防护被静默破坏。校验必须放在 db 层，
// 因为 UI 与 agent 工具是两条独立入口，只拦其中一条等于没拦。
func TestValidateConstraintTextBounds(t *testing.T) {
	// 空白一律拒绝：纯空白落库后是一条「看不见的约束」。
	for _, in := range []string{"", "   ", "\t\n", "  \r\n "} {
		if _, err := ValidateConstraintText(in); err == nil {
			t.Errorf("ValidateConstraintText(%q) 应被拒绝", in)
		}
	}

	// 正常内容裁掉首尾空白后原样通过。
	got, err := ValidateConstraintText("  仅测当前端口  ")
	if err != nil {
		t.Fatalf("正常约束被拒绝: %v", err)
	}
	if got != "仅测当前端口" {
		t.Fatalf("首尾空白未裁掉: %q", got)
	}

	// 恰好到上限必须通过，多一个 rune 必须拒绝（按 rune 而非字节计数，
	// 否则中文约束会被按 3 倍长度误判）。
	out, err := ValidateConstraintText(strings.Repeat("界", MaxConstraintTextRunes))
	if err != nil {
		t.Fatalf("上限内的约束应通过: %v", err)
	}
	if n := len([]rune(out)); n != MaxConstraintTextRunes {
		t.Fatalf("上限内的内容被改写: %d runes", n)
	}
	if _, err := ValidateConstraintText(strings.Repeat("界", MaxConstraintTextRunes+1)); err == nil {
		t.Fatal("超过上限的约束应被拒绝")
	}
}

// TestValidateConstraintTextRuneCounting 专门钉住「按 rune 计数」这一点：
// 用 ASCII 断言会掩盖按字节计数的实现（ASCII 下两者相同），而按字节计数会把
// 中文约束的可用长度砍到 1/3，用户看到的上限与文档不符。
func TestValidateConstraintTextRuneCounting(t *testing.T) {
	multi := strings.Repeat("禁", MaxConstraintTextRunes) // 3*N 字节、N rune
	if _, err := ValidateConstraintText(multi); err != nil {
		t.Fatalf("按 rune 计数时 %d 个中文应通过，实际 %v", MaxConstraintTextRunes, err)
	}
	if _, err := ValidateConstraintText(multi + "止"); err == nil {
		t.Fatal("按 rune 计数时超出一个中文应被拒绝")
	}
}
