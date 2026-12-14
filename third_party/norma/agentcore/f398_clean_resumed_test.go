package agentcore

import (
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// F398 · cleanResumed 必须处理**中间**悬空，不能只看末尾。
//
// 生产实证（transcript 探针 zz_probe8）：把一条 tool_result 行换成 100 字节 NUL 后，
// LoadTolerant 跳过它、其余照常加载，留下 `dangling_mid_file=1` —— 一个中间的
// tool_use 没有对应 result。Anthropic/OpenAI 对这种请求返回 400，Resume 后的第一轮直接失败。
//
// 旧实现是 `for len(msgs) > 0 { last := ...; if last.Role == assistant && len(ToolUses()) > 0 { drop } }`，
// 只从**末尾**往前裁。中间悬空会原样通过。
func TestCleanResumedDropsMidFileDangling(t *testing.T) {
	msgs := []llm.Message{
		llm.UserText("start"),
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockToolUse, ID: "toolu_orphan", Name: "read_file", Input: []byte(`{}`)},
		}},
		// ← 这里本该有 tool_result，但那一行损坏被跳过了
		llm.UserText("continue"),
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			llm.TextBlock("done"),
		}},
	}

	got := cleanResumed(msgs)

	// 悬空的 tool_use 必须被摘掉。
	for _, m := range got {
		for _, b := range m.Content {
			if b.Type == llm.BlockToolUse && b.ID == "toolu_orphan" {
				t.Fatalf("中间悬空的 tool_use 未被摘掉 —— API 会 400：%+v", got)
			}
		}
	}

	// 整条只含悬空 tool_use 的 assistant 消息也应消失（否则留下空消息）。
	for _, m := range got {
		if m.Role == llm.RoleAssistant && len(m.Content) == 0 {
			t.Fatalf("留下了空的 assistant 消息：%+v", got)
		}
	}

	// 有效内容必须保留。
	var texts []string
	for _, m := range got {
		for _, b := range m.Content {
			if b.Type == llm.BlockText {
				texts = append(texts, b.Text)
			}
		}
	}
	joined := strings.Join(texts, "|")
	if !strings.Contains(joined, "start") || !strings.Contains(joined, "continue") || !strings.Contains(joined, "done") {
		t.Fatalf("有效消息被误删，剩：%q", joined)
	}
}

// 配平的 tool_use/result 必须**原样保留**（不能误伤）。
func TestCleanResumedKeepsPairedToolCalls(t *testing.T) {
	msgs := []llm.Message{
		llm.UserText("go"),
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockToolUse, ID: "toolu_ok", Name: "read_file", Input: []byte(`{}`)},
		}},
		{Role: llm.RoleUser, Content: []llm.ContentBlock{
			{Type: llm.BlockToolResult, ToolUseID: "toolu_ok", Content: []llm.ContentBlock{llm.TextBlock("file contents")}},
		}},
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			llm.TextBlock("summary"),
		}},
	}

	got := cleanResumed(msgs)

	if len(got) != len(msgs) {
		t.Fatalf("配平的工具调用被误删：期望 %d 条，实际 %d 条", len(msgs), len(got))
	}
	found := false
	for _, m := range got {
		for _, b := range m.Content {
			if b.Type == llm.BlockToolUse && b.ID == "toolu_ok" {
				found = true
			}
		}
	}
	if !found {
		t.Fatal("配平的 tool_use 被误删")
	}
}

// 末尾悬空的旧场景必须仍然有效（回归保护）。
func TestCleanResumedStillDropsTrailingDangling(t *testing.T) {
	msgs := []llm.Message{
		llm.UserText("go"),
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockToolUse, ID: "toolu_tail", Name: "read_file", Input: []byte(`{}`)},
		}},
	}

	got := cleanResumed(msgs)
	if len(got) != 1 || got[0].Role != llm.RoleUser {
		t.Fatalf("末尾悬空未被裁掉：%+v", got)
	}
}
