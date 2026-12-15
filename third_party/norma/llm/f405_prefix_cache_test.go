package llm

import (
	"encoding/json"
	"strings"
	"testing"
)

// F405: Mid-loop harness-injected RoleUser messages (TodoReminder, SkillInvocation,
// TaskNotification, Settlement prompt) following role:"tool" must fold onto the
// trailing role:"tool" message in toOpenAIMessages instead of emitting a new
// role:"user" (which triggers DeepSeek drop_thinking=True cache invalidation).
// Real human user messages and multimodal messages must NEVER be folded.
func TestF405OpenAIFoldsMidLoopHarnessInjectionsIntoTrailingTool(t *testing.T) {
	base := []Message{
		UserText("initial human task"),
		{Role: RoleAssistant, Content: []ContentBlock{
			{Type: BlockThinking, Thinking: "plan step 1"},
			{Type: BlockToolUse, ID: "call_1", Name: "Bash", Input: json.RawMessage(`{"command":"ls"}`)},
		}},
		{Role: RoleUser, Content: []ContentBlock{
			ToolResultText("call_1", "main.go", false),
		}},
	}

	t.Run("todo_skill_task_settlement_all_fold_into_tool", func(t *testing.T) {
		msgs := append([]Message{}, base...)
		msgs = append(msgs,
			TodoReminderMessage("1. [in_progress] audit"),
			SkillInvocationMessage("pentest", "/skills/pentest", "check auth"),
			UserText("<task-notification>\n  <task-id>t1</task-id>\n</task-notification>"),
			HarnessUserText("SETTLE_NOW checkpoint findings"),
		)
		oa := toOpenAIMessages("sys", msgs)
		// Expected: system, user(initial), assistant(call_1), tool(call_1 with all 4 folded)
		if len(oa) != 4 {
			t.Fatalf("len(oa)=%d, want 4 (no extra role:user messages): %+v", len(oa), oa)
		}
		if oa[3].Role != "tool" || oa[3].ToolCallID != "call_1" {
			t.Fatalf("oa[3]=%+v, want role:tool call_1", oa[3])
		}
		content, ok := oa[3].Content.(string)
		if !ok {
			t.Fatalf("oa[3].Content type=%T, want string", oa[3].Content)
		}
		for _, want := range []string{
			"main.go\n\n<system-reminder>",
			"TodoWrite tool",
			"<invoked-skill name=\"pentest\"",
			"<task-notification>",
			"SETTLE_NOW checkpoint findings",
		} {
			if !strings.Contains(content, want) {
				t.Fatalf("folded tool content missing %q:\n%s", want, content)
			}
		}
		// Exactly ONE role:"user" message (the initial human prompt at index 1).
		userCount := 0
		for _, m := range oa {
			if m.Role == "user" {
				userCount++
			}
		}
		if userCount != 1 {
			t.Fatalf("userCount=%d, want 1 (only original human turn)", userCount)
		}
	})

	t.Run("real_human_user_message_never_folded", func(t *testing.T) {
		msgs := append([]Message{}, base...)
		msgs = append(msgs, UserText("human follow-up question"))
		oa := toOpenAIMessages("sys", msgs)
		if len(oa) != 5 {
			t.Fatalf("len(oa)=%d, want 5 (human user turn must stay standalone): %+v", len(oa), oa)
		}
		if oa[4].Role != "user" || oa[4].Content != "human follow-up question" {
			t.Fatalf("human turn altered: %+v", oa[4])
		}
	})

	t.Run("multimodal_user_message_with_image_never_folded", func(t *testing.T) {
		msgs := append([]Message{}, base...)
		imgMsg := UserImage(ImagePNG, f370PNG, "see screenshot")
		imgMsg.HarnessInjected = true // even if erroneously flagged, images must never fold
		msgs = append(msgs, imgMsg)
		oa := toOpenAIMessages("sys", msgs)
		if len(oa) != 5 {
			t.Fatalf("len(oa)=%d, want 5 (image message must never fold): %+v", len(oa), oa)
		}
		if oa[4].Role != "user" {
			t.Fatalf("oa[4].Role=%q, want user", oa[4].Role)
		}
	})

	t.Run("harness_message_after_assistant_stays_user", func(t *testing.T) {
		msgs := []Message{
			UserText("hi"),
			{Role: RoleAssistant, Content: []ContentBlock{TextBlock("done")}},
			HarnessUserText("task finished"),
		}
		oa := toOpenAIMessages("", msgs)
		if len(oa) != 3 || oa[2].Role != "user" || oa[2].Content != "task finished" {
			t.Fatalf("after assistant, harness message must stay role:user, got %+v", oa)
		}
	})

	t.Run("harness_message_after_tool_image_stays_user", func(t *testing.T) {
		msgs := []Message{
			UserText("look"),
			{Role: RoleAssistant, Content: []ContentBlock{
				{Type: BlockToolUse, ID: "c1", Name: "Read", Input: json.RawMessage(`{}`)},
			}},
			{Role: RoleUser, Content: []ContentBlock{
				ToolResultBlocks("c1", []ContentBlock{
					TextBlock("caption"),
					ImageBlock(ImagePNG, f370PNG),
				}, false),
			}},
			TodoReminderMessage("1. [pending] check"),
		}
		oa := toOpenAIMessages("", msgs)
		// user, assistant, tool(c1), user(img for c1), user(todo reminder)
		if len(oa) != 5 || oa[3].Role != "user" || oa[4].Role != "user" {
			t.Fatalf("after synthetic image user msg, reminder must stay standalone user: %+v", oa)
		}
	})
}

// F405: OpenAI response & SSE frame parsers must fall back to DeepSeek's
// top-level prompt_cache_hit_tokens when prompt_tokens_details.cached_tokens == 0.
func TestF405OpenAIUsagePromptCacheHitTokensFallback(t *testing.T) {
	t.Run("non_streaming_fallback", func(t *testing.T) {
		raw := []byte(`{
			"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],
			"usage":{"prompt_tokens":10000,"completion_tokens":50,"prompt_cache_hit_tokens":9500}
		}`)
		_, _, u, err := parseOpenAIResponse(raw)
		if err != nil {
			t.Fatalf("parseOpenAIResponse: %v", err)
		}
		if u.InputTokens != 10000 || u.OutputTokens != 50 || u.CacheReadTokens != 9500 {
			t.Fatalf("usage=%+v, want Input=10000 Output=50 CacheRead=9500", u)
		}
	})

	t.Run("non_streaming_prefers_cached_tokens_when_both_present", func(t *testing.T) {
		raw := []byte(`{
			"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],
			"usage":{
				"prompt_tokens":10000,
				"completion_tokens":50,
				"prompt_cache_hit_tokens":9500,
				"prompt_tokens_details":{"cached_tokens":9600}
			}
		}`)
		_, _, u, err := parseOpenAIResponse(raw)
		if err != nil {
			t.Fatalf("parseOpenAIResponse: %v", err)
		}
		if u.CacheReadTokens != 9600 {
			t.Fatalf("CacheReadTokens=%d, want 9600 (no double-count)", u.CacheReadTokens)
		}
	})

	t.Run("streaming_frame_fallback", func(t *testing.T) {
		frame := `{"choices":[],"usage":{"prompt_tokens":8000,"completion_tokens":40,"prompt_cache_hit_tokens":7800}}`
		_, _, u, hasUsage := parseOpenAIFrame(frame, map[int]bool{})
		if !hasUsage {
			t.Fatal("expected hasUsage=true")
		}
		if u.InputTokens != 8000 || u.OutputTokens != 40 || u.CacheReadTokens != 7800 {
			t.Fatalf("usage=%+v, want Input=8000 Output=40 CacheRead=7800", u)
		}
	})
}

// F405: Anthropic buildBody must emit <= 4 valid ephemeral cache_control
// breakpoints across system, last tool, and trailing eligible message block,
// skipping thinking and empty text blocks.
func TestF405AnthropicMultiBreakpointCacheControl(t *testing.T) {
	p := &anthropicProvider{cfg: Config{Model: "claude-sonnet-4-5", ThinkingType: "enabled"}}
	req := CompletionRequest{
		System:          []string{"static sys", "dynamic sys"},
		DynamicBoundary: 1,
		Tools: []ToolSchema{
			{Name: "Read", Description: "read", InputSchema: map[string]any{"type": "object"}},
			{Name: "Bash", Description: "bash", InputSchema: map[string]any{"type": "object"}},
		},
		Messages: []Message{
			UserText("turn 1"),
			{Role: RoleAssistant, Content: []ContentBlock{
				{Type: BlockThinking, Thinking: "thought", Signature: "sig"},
				TextBlock("answer 1"),
			}},
			{Role: RoleUser, Content: []ContentBlock{
				TextBlock("turn 2"),
				TextBlock(""), // empty trailing text must be skipped for cache_control
			}},
		},
	}
	raw, err := p.buildBody(req, true)
	if err != nil {
		t.Fatalf("buildBody: %v", err)
	}
	var body anthropicReq
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("unmarshal: %v", err)
	}

	breakpoints := 0
	// 1. System: static prefix cached, dynamic suffix not cached.
	if len(body.System) != 2 || body.System[0].CacheControl == nil || body.System[1].CacheControl != nil {
		t.Fatalf("system breakpoints wrong: %+v", body.System)
	}
	breakpoints++

	// 2. Tools: only the last tool carries cache_control.
	if len(body.Tools) != 2 || body.Tools[0].CacheControl != nil || body.Tools[1].CacheControl == nil {
		t.Fatalf("tool breakpoints wrong: %+v", body.Tools)
	}
	if body.Tools[1].CacheControl["type"] != "ephemeral" {
		t.Fatalf("tool cache_control=%v", body.Tools[1].CacheControl)
	}
	breakpoints++

	// 3. Trailing message: non-empty "turn 2" block gets cache_control, empty text skipped.
	lastMsg := body.Messages[len(body.Messages)-1]
	if lastMsg.Content[0].CacheControl == nil || lastMsg.Content[0].CacheControl["type"] != "ephemeral" {
		t.Fatalf("last non-empty content block missing cache_control: %+v", lastMsg.Content)
	}
	if lastMsg.Content[1].CacheControl != nil {
		t.Fatalf("empty text block must not receive cache_control: %+v", lastMsg.Content[1])
	}
	breakpoints++

	if breakpoints > 4 {
		t.Fatalf("breakpoints=%d exceeds Anthropic limit of 4", breakpoints)
	}

	// Verify thinking-only trailing block does NOT get cache_control (falls back to earlier block).
	req2 := CompletionRequest{
		Messages: []Message{
			UserText("hi"),
			{Role: RoleAssistant, Content: []ContentBlock{
				{Type: BlockThinking, Thinking: "deep thought", Signature: "sig2"},
			}},
		},
	}
	raw2, err := p.buildBody(req2, false)
	if err != nil {
		t.Fatalf("buildBody thinking-only: %v", err)
	}
	var body2 anthropicReq
	if err := json.Unmarshal(raw2, &body2); err != nil {
		t.Fatalf("unmarshal2: %v", err)
	}
	if body2.Messages[1].Content[0].CacheControl != nil {
		t.Fatalf("thinking block must never receive cache_control: %+v", body2.Messages[1].Content[0])
	}
	if body2.Messages[0].Content[0].CacheControl == nil {
		t.Fatalf("expected fallback cache_control on prior eligible user block")
	}
}

// F405: BudgetImages omitted older image placeholders must stay 100%
// byte-constant across turns regardless of how many newer images / bytes are kept.
func TestF405ImageBudgetOmittedNoticeConstantAcrossTurns(t *testing.T) {
	// Direct unit check across varied keptCount (>0) and keptBytes.
	n1 := omittedImageNotice(2<<20, 1, 1<<20)
	n2 := omittedImageNotice(2<<20, 15, 12<<20)
	n3 := omittedImageNotice(2<<20, MaxRequestImages, MaxRequestImageBytes)
	if n1 != n2 || n2 != n3 {
		t.Fatalf("omittedImageNotice varied with keptCount/keptBytes:\n1=%q\n2=%q\n3=%q", n1, n2, n3)
	}

	// Multi-turn check: once oldest image is omitted at turn N (21 images),
	// adding another image on turn N+1 (22 images) with a different byte size
	// must leave turn 1's omitted placeholder byte-for-byte identical.
	img1 := ImageBlock(ImagePNG, imgB64(t, 2048))
	msgsTurnA := []Message{{Role: RoleUser, Content: []ContentBlock{TextBlock("t0"), img1}}}
	for range MaxRequestImages {
		msgsTurnA = append(msgsTurnA, Message{Role: RoleUser, Content: []ContentBlock{ImageBlock(ImagePNG, imgB64(t, 1024))}})
	}
	outA := BudgetImages(msgsTurnA)
	noticeA := outA[0].Content[1].Text

	msgsTurnB := append(append([]Message{}, msgsTurnA...), Message{Role: RoleUser, Content: []ContentBlock{ImageBlock(ImagePNG, imgB64(t, 4096))}})
	outB := BudgetImages(msgsTurnB)
	noticeB := outB[0].Content[1].Text

	if !strings.Contains(noticeA, "image not sent") {
		t.Fatalf("expected oldest image omitted on turn A, got %q", noticeA)
	}
	if noticeA != noticeB {
		t.Fatalf("F405: oldest omitted image notice mutated between turns:\nA=%q\nB=%q", noticeA, noticeB)
	}
}
