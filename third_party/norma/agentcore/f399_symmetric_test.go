package agentcore

import (
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// R397 Q5 · 反向悬空必须也处理：坏行落在 **tool_use 行**上时，会剩一个孤立的
// tool_result（它的发起者丢了）。
//
// F398 原来只收 tool_result 去反摘 tool_use，反过来的方向完全没处理：
//
//	OpenAI : "tool message must be a response to a preceding tool_calls"
//	Anthropic: "unexpected tool_use_id"
//
// 两边都 400。F398 把一个 400 换成了另一个 400 ——— 只修了一半。
func TestCleanResumedDropsOrphanToolResult(t *testing.T) {
	msgs := []llm.Message{
		llm.UserText("start"),
		// ← 这里本该有 assistant 的 tool_use，但那一行损坏被跳过了
		{Role: llm.RoleUser, Content: []llm.ContentBlock{
			{Type: llm.BlockToolResult, ToolUseID: "toolu_missing", Content: []llm.ContentBlock{llm.TextBlock("result")}},
		}},
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			llm.TextBlock("done"),
		}},
	}

	got := cleanResumed(msgs)

	// 孤立的 tool_result 必须被摘掉。
	for _, m := range got {
		for _, b := range m.Content {
			if b.Type == llm.BlockToolResult && b.ToolUseID == "toolu_missing" {
				t.Fatalf("孤立的 tool_result 未被摘掉 —— API 会 400：%+v", got)
			}
		}
	}
}

// R397 Q4 · 删掉一条 assistant 后，可能让**两条 user 相邻**。
// Anthropic 要求角色交替，连着两条 user 也 400。
func TestCleanResumedMergesAdjacentSameRole(t *testing.T) {
	msgs := []llm.Message{
		llm.UserText("first"),
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockToolUse, ID: "toolu_gone", Name: "read_file", Input: []byte(`{}`)},
		}},
		// 这条 assistant 因为上面只有悬空 tool_use，整条会被删掉
		llm.UserText("second"),
	}

	got := cleanResumed(msgs)

	// 不能出现相邻同角色。
	for i := 1; i < len(got); i++ {
		if got[i].Role == got[i-1].Role {
			t.Fatalf("出现相邻同角色消息（%s 在 %d 和 %d）—— Anthropic 会 400：%+v",
				got[i].Role, i-1, i, got)
		}
	}

	// 两条 user 的文本都必须保留（合并不是丢弃）。
	joined := ""
	for _, m := range got {
		for _, b := range m.Content {
			if b.Type == llm.BlockText {
				joined += b.Text + "|"
			}
		}
	}
	if !containsStr(joined, "first") || !containsStr(joined, "second") {
		t.Fatalf("合并时丢失了文本：%q", joined)
	}
}

func containsStr(s, sub string) bool {
	return len(s) >= len(sub) && (func() bool {
		for i := 0; i+len(sub) <= len(s); i++ {
			if s[i:i+len(sub)] == sub {
				return true
			}
		}
		return false
	}())
}
