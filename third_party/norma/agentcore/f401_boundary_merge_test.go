package agentcore

import (
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// R399 · 合并相邻同角色消息时**必须排除压缩边界标记**。
//
// 压缩后的历史本身就是 `boundary(user) + summary(user)` 两条相邻 user
// （compaction.go 的 `out = append(out, boundary, summaryMsg)`，transcript 按消息写盘）。
//
// 一旦本次清理命中 orphan（正是 F398 针对的损坏 transcript 场景），这两条就会被
// 合并成「一条两块的消息」：
//
//   - `llm.IsBoundaryMarker` 要求 `len(Content)==1` ⇒ 合并后返回 false
//   - `MessagesForAPI` 不再从边界切分 ⇒ Resume 后把**边界之前的原始历史**重新发给模型
//     （上下文爆掉 / 触发重复压缩）
//   - compact_boundary 块在 anthropic 适配器里没有对应 case，会被静默丢弃
func TestCleanResumedKeepsBoundaryMarkerSeparate(t *testing.T) {
	boundary := llm.Message{
		Role:    llm.RoleUser,
		Content: []llm.ContentBlock{{Type: llm.BlockCompactBoundary}},
	}
	summary := llm.UserText("summary of earlier work")

	msgs := []llm.Message{
		llm.UserText("old"),
		// 一条只有悬空 tool_use 的 assistant —— 删掉后 boundary 与 summary 会相邻
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockToolUse, ID: "toolu_gone", Name: "read_file", Input: []byte(`{}`)},
		}},
		boundary,
		summary,
	}

	got := cleanResumed(msgs)

	// 边界标记必须仍然能识别。
	found := false
	for _, m := range got {
		if llm.IsBoundaryMarker(m) {
			found = true
		}
	}
	if !found {
		t.Fatalf("边界标记被合并掉了 —— MessagesForAPI 不再从边界切分，"+
			"原始历史会被重新发给模型：%+v", got)
	}

	// 相邻同角色可以存在（boundary + summary 就是），但**不能**是「两块合并成一块」。
	for _, m := range got {
		hasBoundary := false
		hasOther := false
		for _, b := range m.Content {
			if b.Type == llm.BlockCompactBoundary {
				hasBoundary = true
			} else {
				hasOther = true
			}
		}
		if hasBoundary && hasOther {
			t.Fatalf("边界标记与其它内容被合并进同一条消息：%+v", m)
		}
	}
}

// 反向：普通的两条相邻 user（都不含边界）仍然应该被合并。
func TestCleanResumedStillMergesPlainAdjacentUsers(t *testing.T) {
	msgs := []llm.Message{
		llm.UserText("first"),
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockToolUse, ID: "toolu_gone", Name: "read_file", Input: []byte(`{}`)},
		}},
		llm.UserText("second"),
	}

	got := cleanResumed(msgs)
	if len(got) != 1 {
		t.Fatalf("普通相邻 user 应合并成 1 条，实际 %d 条：%+v", len(got), got)
	}
	if got[0].Text() != "firstsecond" && got[0].Text() != "first|second" {
		// 文本拼接方式可能变，只断言两条都在
		joined := got[0].Text()
		if !containsStr(joined, "first") || !containsStr(joined, "second") {
			t.Fatalf("合并后丢失文本：%q", joined)
		}
	}
}
