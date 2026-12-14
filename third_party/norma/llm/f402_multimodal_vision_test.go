package llm

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// TestF402TurnImagesSurviveTurn2ToolResultAndReminders verifies NC-02:
// Turn 2+ requests whose trailing RoleUser messages are tool_result blocks or
// todo reminders must still re-attach TurnImages onto the manifest user turn,
// while preserving summarizer isolation when no user turn names any image path.
func TestF402TurnImagesSurviveTurn2ToolResultAndReminders(t *testing.T) {
	ResetVisionState("")
	t.Cleanup(func() { ResetVisionState("") })

	path := "/w/uploads/turn2.png"
	ctx := WithTurnImages(context.Background(), []TurnImage{f370Image(path)})

	// Turn 2+ history: original user manifest -> assistant tool_use -> tool_result -> reminder.
	msgs := []Message{
		UserText("请分析这张截图\n" + path),
		{
			Role: RoleAssistant,
			Content: []ContentBlock{
				{Type: BlockToolUse, ID: "call_1", Name: "Bash", Input: json.RawMessage(`{"command":"echo hi"}`)},
			},
		},
		{
			Role: RoleUser,
			Content: []ContentBlock{
				ToolResultText("call_1", "hi", false),
			},
		},
		TodoReminderMessage("<system-reminder>keep going</system-reminder>"),
	}

	t.Run("applyTurnImages_targets_manifest_message", func(t *testing.T) {
		out, outcome := applyTurnImages(ctx, f370Cfg("f402-nc02-direct"), msgs)
		if outcome.Attached != 1 {
			t.Fatalf("NC-02 regression: attached=%d, want 1 on Turn 2+ after tool_result/reminder", outcome.Attached)
		}
		// Pixels must be attached to out[0] (the manifest user turn), NOT out[2] (tool_result) or out[3] (reminder).
		hasImg := func(m Message) bool {
			for _, b := range m.Content {
				if b.Type == BlockImage && b.Data == f370PNG {
					return true
				}
			}
			return false
		}
		if !hasImg(out[0]) {
			t.Fatalf("expected image attached on out[0], got %+v", out[0])
		}
		if hasImg(out[2]) || hasImg(out[3]) {
			t.Fatalf("image should not be attached to trailing tool_result/reminder: out[2]=%+v out[3]=%+v", out[2], out[3])
		}
		// Original caller slice must remain unmutated.
		if hasImg(msgs[0]) {
			t.Fatal("applyTurnImages mutated caller's msgs slice")
		}
	})

	t.Run("all_adapters_emit_pixels_on_turn2", func(t *testing.T) {
		req := CompletionRequest{Messages: msgs}
		for _, tc := range []struct {
			name string
			fn   func() ([]byte, attachOutcome, error)
			want string
		}{
			{"openai", func() ([]byte, attachOutcome, error) {
				return (&openaiProvider{cfg: f370Cfg("f402-t2-oa")}).buildBodyCtx(ctx, req, false)
			}, "data:image/png;base64," + f370PNG},
			{"anthropic", func() ([]byte, attachOutcome, error) {
				return (&anthropicProvider{cfg: f370Cfg("f402-t2-an")}).buildBodyCtx(ctx, req, false)
			}, f370PNG},
			{"openai-responses", func() ([]byte, attachOutcome, error) {
				return (&openaiResponsesProvider{cfg: f370Cfg("f402-t2-resp")}).buildBodyCtx(ctx, req, false)
			}, "data:image/png;base64," + f370PNG},
		} {
			t.Run(tc.name, func(t *testing.T) {
				raw, out, err := tc.fn()
				if err != nil {
					t.Fatalf("buildBodyCtx: %v", err)
				}
				if out.Attached != 1 || !strings.Contains(string(raw), tc.want) {
					t.Fatalf("%s Turn 2+ dropped pixels (attached=%d): %s", tc.name, out.Attached, raw)
				}
			})
		}
	})

	t.Run("summarizer_isolation_preserved", func(t *testing.T) {
		sumMsgs := []Message{
			UserText("Summarize the conversation above concisely."),
			{Role: RoleUser, Content: []ContentBlock{ToolResultText("c9", "unrelated "+path, false)}},
		}
		out, outcome := applyTurnImages(ctx, f370Cfg("f402-nc02-sum"), sumMsgs)
		if outcome.Attached != 0 || outcome.Withheld != "" {
			t.Fatalf("summarizer isolation broken: attached=%d withheld=%q", outcome.Attached, outcome.Withheld)
		}
		if len(out) != len(sumMsgs) {
			t.Fatalf("unexpected message count change: %d vs %d", len(out), len(sumMsgs))
		}
	})

	t.Run("unsupported_model_still_attaches_withheld_notice_on_turn2", func(t *testing.T) {
		cfg := f370Cfg("f402-nc02-blind")
		MarkVisionUnsupported(VisionKey(cfg))
		out, outcome := applyTurnImages(ctx, cfg, msgs)
		if outcome.Attached != 0 || outcome.Withheld == "" {
			t.Fatalf("expected withheld notice on Turn 2+ for unsupported model, got %+v", outcome)
		}
		if !strings.Contains(out[0].Text(), "不支持图片输入") {
			t.Fatalf("expected withheld notice attached to manifest out[0], got %q", out[0].Text())
		}
	})
}

// TestF402OpenAIParallelToolResultsContiguous verifies NC-03: synthetic
// role:"user" image messages produced for BlockToolResult images must appear
// AFTER all contiguous role:"tool" messages for that turn, while preserving
// ImageForToolCall so sanitizeOpenAIMessages still prunes orphaned images.
func TestF402OpenAIParallelToolResultsContiguous(t *testing.T) {
	msgs := []Message{
		UserText("inspect screenshots and code"),
		{
			Role: RoleAssistant,
			Content: []ContentBlock{
				{Type: BlockToolUse, ID: "c1", Name: "Read", Input: json.RawMessage(`{"path":"a.png"}`)},
				{Type: BlockToolUse, ID: "c2", Name: "Read", Input: json.RawMessage(`{"path":"b.png"}`)},
				{Type: BlockToolUse, ID: "c3", Name: "Read", Input: json.RawMessage(`{"path":"app.go"}`)},
			},
		},
		{
			Role: RoleUser,
			Content: []ContentBlock{
				{
					Type:      BlockToolResult,
					ToolUseID: "c1",
					Content: []ContentBlock{
						TextBlock("image a"),
						ImageBlock(ImagePNG, f370PNG),
					},
				},
				{
					Type:      BlockToolResult,
					ToolUseID: "c2",
					Content: []ContentBlock{
						TextBlock("image b"),
						ImageBlock(ImagePNG, f370PNG),
					},
				},
				ToolResultText("c3", "package main", false),
			},
		},
	}

	oa := toOpenAIMessages("", msgs)
	// Expected sequence: user, assistant, tool(c1), tool(c2), tool(c3), user(img c1), user(img c2)
	wantRoles := []string{"user", "assistant", "tool", "tool", "tool", "user", "user"}
	if len(oa) != len(wantRoles) {
		t.Fatalf("len(oa)=%d, want %d: %+v", len(oa), len(wantRoles), oa)
	}
	for i, want := range wantRoles {
		if oa[i].Role != want {
			t.Fatalf("oa[%d].Role=%q, want %q (full roles: %v)", i, oa[i].Role, want, func() []string {
				r := make([]string, len(oa))
				for j, m := range oa {
					r[j] = m.Role
				}
				return r
			}())
		}
	}
	if oa[2].ToolCallID != "c1" || oa[3].ToolCallID != "c2" || oa[4].ToolCallID != "c3" {
		t.Fatalf("tool call IDs out of order: %q %q %q", oa[2].ToolCallID, oa[3].ToolCallID, oa[4].ToolCallID)
	}
	if oa[5].ImageForToolCall != "c1" || oa[6].ImageForToolCall != "c2" {
		t.Fatalf("ImageForToolCall not preserved: %q %q", oa[5].ImageForToolCall, oa[6].ImageForToolCall)
	}

	// Verify sanitizeOpenAIMessages still prunes an orphaned synthetic image when its tool_call is gone.
	oa[1].ToolCalls = oa[1].ToolCalls[1:] // drop c1 from assistant's tool_calls
	cleaned := sanitizeOpenAIMessages(oa, false)
	for _, m := range cleaned {
		if m.ToolCallID == "c1" || m.ImageForToolCall == "c1" {
			t.Fatalf("orphaned c1 tool/image survived sanitizeOpenAIMessages: %+v", m)
		}
	}
	var sawC2Img bool
	for _, m := range cleaned {
		if m.ImageForToolCall == "c2" {
			sawC2Img = true
		}
	}
	if !sawC2Img {
		t.Fatal("surviving c2 synthetic image message was unexpectedly pruned")
	}
}

// TestF402AnthropicStreamNotesVisionOutcomes verifies NC-05: anthropicProvider.Stream
// records vision acceptance on io.EOF, heals expired probes, records SSE vision
// refusals, does NOT mark supported on early consumer break, and redacts BaseURL logs.
func TestF402AnthropicStreamNotesVisionOutcomes(t *testing.T) {
	t.Run("eof_marks_supported_and_heals_decayed_probe", func(t *testing.T) {
		ResetVisionState("")
		t.Cleanup(func() { ResetVisionState("") })

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("content-type", "text/event-stream")
			w.Write([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"seen\"}}\n\n"))
			w.Write([]byte("event: message_delta\ndata: {\"type\":\"message_delta\",\"delta\":{\"stop_reason\":\"end_turn\"}}\n\n"))
			w.Write([]byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
		}))
		defer srv.Close()

		cfg := Config{Format: FormatAnthropic, BaseURL: srv.URL, Model: "f402-an-ok"}
		path := "/w/uploads/an.png"
		ctx := WithTurnImages(context.Background(), []TurnImage{f370Image(path)})
		p := &anthropicProvider{cfg: cfg}

		// First: unknown -> supported on normal EOF.
		for _, err := range p.Stream(ctx, CompletionRequest{Messages: f370Turn(path)}) {
			if err != nil {
				t.Fatalf("Stream err: %v", err)
			}
		}
		if got := VisionStateOf(VisionKey(cfg)); got != VisionSupported {
			t.Fatalf("NC-05: state after Anthropic Stream EOF = %q, want %q", got, VisionSupported)
		}

		// Second: simulate F379 24h decayed unsupported verdict healing via Anthropic Stream.
		MarkVisionUnsupported(VisionKey(cfg))
		ageVisionVerdict(VisionKey(cfg), time.Now().Add(-25*time.Hour))
		for _, err := range p.Stream(ctx, CompletionRequest{Messages: f370Turn(path)}) {
			if err != nil {
				t.Fatalf("probe Stream err: %v", err)
			}
		}
		if got := VisionStateOf(VisionKey(cfg)); got != VisionSupported {
			t.Fatalf("NC-05: decayed probe did not heal to supported, got %q", got)
		}
		// Probe window must be cleared so the immediate next turn sends pixels (not "正在复测中").
		_, out, err := p.buildBodyCtx(ctx, CompletionRequest{Messages: f370Turn(path)}, true)
		if err != nil || out.Attached != 1 {
			t.Fatalf("post-heal turn did not attach pixels: out=%+v err=%v", out, err)
		}
	})

	t.Run("sse_error_vision_refusal_marks_unsupported", func(t *testing.T) {
		ResetVisionState("")
		t.Cleanup(func() { ResetVisionState("") })

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("content-type", "text/event-stream")
			w.Write([]byte("event: error\ndata: {\"type\":\"error\",\"error\":{\"message\":\"image input is not supported by this model\"}}\n\n"))
		}))
		defer srv.Close()

		cfg := Config{Format: FormatAnthropic, BaseURL: srv.URL, Model: "f402-an-sse-refuse"}
		path := "/w/uploads/an2.png"
		ctx := WithTurnImages(context.Background(), []TurnImage{f370Image(path)})
		p := &anthropicProvider{cfg: cfg}

		var gotErr error
		for _, err := range p.Stream(ctx, CompletionRequest{Messages: f370Turn(path)}) {
			if err != nil {
				gotErr = err
				break
			}
		}
		if gotErr == nil {
			t.Fatal("expected SSE error")
		}
		if got := VisionStateOf(VisionKey(cfg)); got != VisionUnsupported {
			t.Fatalf("NC-05: SSE vision refusal did not mark unsupported, got %q", got)
		}
	})

	t.Run("early_consumer_break_does_not_mark_supported", func(t *testing.T) {
		ResetVisionState("")
		t.Cleanup(func() { ResetVisionState("") })

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("content-type", "text/event-stream")
			w.Write([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"a\"}}\n\n"))
			w.Write([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"b\"}}\n\n"))
			w.Write([]byte("event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"))
		}))
		defer srv.Close()

		cfg := Config{Format: FormatAnthropic, BaseURL: srv.URL, Model: "f402-an-break"}
		path := "/w/uploads/an3.png"
		ctx := WithTurnImages(context.Background(), []TurnImage{f370Image(path)})
		p := &anthropicProvider{cfg: cfg}

		for ev, err := range p.Stream(ctx, CompletionRequest{Messages: f370Turn(path)}) {
			if err != nil {
				t.Fatalf("unexpected err: %v", err)
			}
			if ev.Type == SETextDelta {
				break // stop consumer early before EOF
			}
		}
		if got := VisionStateOf(VisionKey(cfg)); got != VisionUnknown {
			t.Fatalf("early consumer break must not mark supported, got %q", got)
		}
	})

	t.Run("truncated_stream_read_error_does_not_mark_supported", func(t *testing.T) {
		ResetVisionState("")
		t.Cleanup(func() { ResetVisionState("") })

		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.Header().Set("content-type", "text/event-stream")
			w.Header().Set("content-length", "4096")
			w.WriteHeader(http.StatusOK)
			_, _ = w.Write([]byte("event: content_block_delta\ndata: {\"type\":\"content_block_delta\",\"delta\":{\"type\":\"text_delta\",\"text\":\"partial\"}}\n\n"))
			if f, ok := w.(http.Flusher); ok {
				f.Flush()
			}
			// Close connection early before content-length so scan.next() returns a read error (serr != io.EOF).
			if hj, ok := w.(http.Hijacker); ok {
				if conn, _, err := hj.Hijack(); err == nil {
					_ = conn.Close()
				}
			}
		}))
		defer srv.Close()

		cfg := Config{Format: FormatAnthropic, BaseURL: srv.URL, Model: "f402-an-serr"}
		path := "/w/uploads/an4.png"
		ctx := WithTurnImages(context.Background(), []TurnImage{f370Image(path)})
		p := &anthropicProvider{cfg: cfg}

		var gotErr error
		for _, err := range p.Stream(ctx, CompletionRequest{Messages: f370Turn(path)}) {
			if err != nil {
				gotErr = err
				break
			}
		}
		if gotErr == nil {
			t.Fatal("expected stream read error on truncated body")
		}
		if got := VisionStateOf(VisionKey(cfg)); got != VisionUnknown {
			t.Fatalf("non-vision stream read error must keep state unknown, got %q", got)
		}
	})
}

// TestF402VisionTransitionLineRedactsCredentials verifies NC-09: state
// transition logs must redact userinfo, paths, and query-string API keys from
// BaseURL.
func TestF402VisionTransitionLineRedactsCredentials(t *testing.T) {
	ResetVisionState("")
	ResetVisionStats()
	t.Cleanup(func() { ResetVisionState(""); ResetVisionStats() })

	cfg := Config{
		Format:  FormatAnthropic,
		BaseURL: "https://alice:TOPSECRET_PW@gw.example.com/v1/secret-path?api_key=MY_QUERY_KEY&token=TOK123",
		APIKey:  "SK-DO-NOT-LOG",
		Model:   "f402-redact-model",
	}
	flush := f378CaptureLog(t)
	MarkVisionSupported(VisionKey(cfg))
	MarkVisionUnsupported(VisionKey(cfg))
	logs := strings.Join(flush(), "\n")

	if !strings.Contains(logs, "https://gw.example.com") {
		t.Fatalf("transition log should keep redacted host for diagnostics:\n%s", logs)
	}
	for _, secret := range []string{"TOPSECRET_PW", "MY_QUERY_KEY", "TOK123", "SK-DO-NOT-LOG", "/v1/secret-path"} {
		if strings.Contains(logs, secret) {
			t.Fatalf("NC-09 leak: transition log exposed %q:\n%s", secret, logs)
		}
	}
}
