package llm

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
)

func TestF409ResponsesFoldsHarnessInjectedUserMessages(t *testing.T) {
	msgs := []Message{
		UserText("initial task prompt"),
		{Role: RoleAssistant, Content: []ContentBlock{
			{Type: BlockToolUse, ID: "call_1", Name: "Bash", Input: []byte(`{"command":"ls"}`)},
		}},
		{Role: RoleUser, Content: []ContentBlock{
			{Type: BlockToolResult, ToolUseID: "call_1", Content: []ContentBlock{TextBlock("file.txt")}},
		}},
		TodoReminderMessage("<system-reminder>update todos</system-reminder>"),
		SkillInvocationMessage("web-recon", "/skills/web-recon", "Step 1: inspect headers"),
		HarnessUserText("settlement wrap-up reminder"),
		UserText("real human follow-up"),
	}

	items := toResponsesInput(msgs)
	// Expected wire sequence:
	// [0] user("initial task prompt")
	// [1] function_call(call_1)
	// [2] function_call_output(call_1) with all three harness-injected messages folded in
	// [3] user("real human follow-up") — real human turn NEVER folded
	if len(items) != 4 {
		t.Fatalf("len(items) = %d, want 4; got %+v", len(items), items)
	}
	if items[0].Role != "user" || items[0].Content != "initial task prompt" {
		t.Fatalf("items[0] = %+v", items[0])
	}
	if items[1].Type != "function_call" || items[1].CallID != "call_1" {
		t.Fatalf("items[1] = %+v", items[1])
	}
	if items[2].Type != "function_call_output" || items[2].CallID != "call_1" {
		t.Fatalf("items[2] = %+v", items[2])
	}
	for _, want := range []string{"file.txt", "<system-reminder>update todos</system-reminder>", "Step 1: inspect headers", "settlement wrap-up reminder"} {
		if !strings.Contains(items[2].Output, want) {
			t.Errorf("function_call_output.Output missing folded harness message %q:\n%s", want, items[2].Output)
		}
	}
	if items[3].Role != "user" || items[3].Content != "real human follow-up" {
		t.Fatalf("real human turn was altered: %+v", items[3])
	}
}

func TestF409ResponsesDoesNotFoldWithoutPrecedingToolOutput(t *testing.T) {
	msgs := []Message{
		UserText("initial"),
		{Role: RoleAssistant, Content: []ContentBlock{TextBlock("plain reply")}},
		HarnessUserText("settlement after text-only turn"),
	}
	items := toResponsesInput(msgs)
	if len(items) != 3 {
		t.Fatalf("len(items) = %d, want 3; got %+v", len(items), items)
	}
	if items[2].Role != "user" || items[2].Content != "settlement after text-only turn" {
		t.Fatalf("items[2] = %+v, want standalone user item", items[2])
	}
}

func TestF409ResponsesUsagePromptCacheHitTokensFallback(t *testing.T) {
	raw := []byte(`{
		"status":"completed",
		"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],
		"usage":{"input_tokens":10000,"output_tokens":50,"prompt_cache_hit_tokens":9600}
	}`)
	_, _, u, err := parseResponsesResponse(raw)
	if err != nil {
		t.Fatalf("parseResponsesResponse: %v", err)
	}
	if u.InputTokens != 10000 || u.OutputTokens != 50 || u.CacheReadTokens != 9600 {
		t.Fatalf("usage = %+v, want in=10000 out=50 cache_read=9600", u)
	}

	// input_tokens_details.cached_tokens takes precedence when non-zero.
	raw2 := []byte(`{
		"status":"completed",
		"output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],
		"usage":{"input_tokens":10000,"output_tokens":50,"prompt_cache_hit_tokens":1200,"input_tokens_details":{"cached_tokens":9728}}
	}`)
	_, _, u2, err := parseResponsesResponse(raw2)
	if err != nil {
		t.Fatalf("parseResponsesResponse(2): %v", err)
	}
	if u2.CacheReadTokens != 9728 {
		t.Fatalf("CacheReadTokens = %d, want 9728", u2.CacheReadTokens)
	}
}

func TestF409PromptCacheKeyNormalizationAndFallback(t *testing.T) {
	ResetPromptCacheKeySupport()
	t.Cleanup(ResetPromptCacheKeySupport)

	longID := "exp19-worker-i42-" + strings.Repeat("abcdefghij", 8)
	norm := normalizePromptCacheKey(longID)
	if len(norm) > maxPromptCacheKeyLen {
		t.Fatalf("normalized key len = %d > %d: %q", len(norm), maxPromptCacheKeyLen, norm)
	}
	if norm != normalizePromptCacheKey(longID) {
		t.Fatal("normalizePromptCacheKey is non-deterministic")
	}

	// Test Responses Complete: server rejects prompt_cache_key once with HTTP 400,
	// adapter strips it, retries transparently, and skips it on the next call.
	var calls atomic.Int32
	var sawKeyOnCall [3]bool
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		idx := int(calls.Add(1)) - 1
		body, _ := io.ReadAll(r.Body)
		var m map[string]any
		_ = json.Unmarshal(body, &m)
		_, hasKey := m["prompt_cache_key"]
		if idx < len(sawKeyOnCall) {
			sawKeyOnCall[idx] = hasKey
		}
		if hasKey {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"type":"invalid_request_error","message":"unknown parameter: prompt_cache_key"}}`))
			return
		}
		w.Header().Set("content-type", "application/json")
		_, _ = w.Write([]byte(`{"status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"OK"}]}],"usage":{"input_tokens":100,"output_tokens":2}}`))
	}))
	defer srv.Close()

	prov, err := NewProvider(Config{
		Format:     FormatOpenAIResponses,
		BaseURL:    srv.URL,
		APIKey:     "test-key",
		Model:      "test-model",
		HTTPClient: srv.Client(),
	})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	ctx := WithPromptCacheKey(context.Background(), "exp19-worker-i42")
	req := CompletionRequest{Messages: []Message{UserText("ping")}}

	msg, _, _, err := prov.Complete(ctx, req)
	if err != nil {
		t.Fatalf("Complete #1 failed despite fallback: %v", err)
	}
	if msg.Text() != "OK" {
		t.Fatalf("Complete #1 text = %q, want OK", msg.Text())
	}
	// Second call must skip prompt_cache_key immediately (only 1 HTTP request).
	if _, _, _, err := prov.Complete(ctx, req); err != nil {
		t.Fatalf("Complete #2 failed: %v", err)
	}
	if got := calls.Load(); got != 3 {
		t.Fatalf("total HTTP calls = %d, want 3 (1 rejected + 1 fallback + 1 remembered skip)", got)
	}
	if !sawKeyOnCall[0] || sawKeyOnCall[1] || sawKeyOnCall[2] {
		t.Fatalf("sawKeyOnCall = %v, want [true false false]", sawKeyOnCall)
	}
}

func TestF409PromptCacheKeySentOnChatCompletionsAndResponses(t *testing.T) {
	ResetPromptCacheKeySupport()
	t.Cleanup(ResetPromptCacheKeySupport)

	ctx := WithPromptCacheKey(context.Background(), "exp19-worker-i99")
	req := CompletionRequest{Messages: []Message{UserText("hello")}}

	orProv := &openaiResponsesProvider{cfg: Config{Format: FormatOpenAIResponses, BaseURL: "https://api.example.test", Model: "m1"}}
	b1, _, err := orProv.buildBodyCtx(ctx, req, false)
	if err != nil {
		t.Fatalf("responses buildBodyCtx: %v", err)
	}
	var m1 map[string]any
	if err := json.Unmarshal(b1, &m1); err != nil {
		t.Fatal(err)
	}
	if got, _ := m1["prompt_cache_key"].(string); got != "exp19-worker-i99" {
		t.Fatalf("responses prompt_cache_key = %q, want exp19-worker-i99", got)
	}

	oaProv := &openaiProvider{cfg: Config{Format: FormatOpenAI, BaseURL: "https://api.example.test", Model: "m1"}}
	b2, _, err := oaProv.buildBodyCtx(ctx, req, false)
	if err != nil {
		t.Fatalf("openai buildBodyCtx: %v", err)
	}
	var m2 map[string]any
	if err := json.Unmarshal(b2, &m2); err != nil {
		t.Fatal(err)
	}
	if got, _ := m2["prompt_cache_key"].(string); got != "exp19-worker-i99" {
		t.Fatalf("openai prompt_cache_key = %q, want exp19-worker-i99", got)
	}
}

func TestF409DefaultHTTPClientScalesIdlePool(t *testing.T) {
	cl, err := defaultHTTPClient("")
	if err != nil {
		t.Fatalf("defaultHTTPClient: %v", err)
	}
	tr, ok := cl.Transport.(*http.Transport)
	if !ok {
		t.Fatalf("Transport type = %T, want *http.Transport", cl.Transport)
	}
	if tr.MaxIdleConnsPerHost < 64 {
		t.Fatalf("MaxIdleConnsPerHost = %d, want >= 64", tr.MaxIdleConnsPerHost)
	}
	if tr.MaxIdleConns < tr.MaxIdleConnsPerHost {
		t.Fatalf("MaxIdleConns = %d < MaxIdleConnsPerHost = %d", tr.MaxIdleConns, tr.MaxIdleConnsPerHost)
	}
}
