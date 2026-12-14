package llm

import (
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// =============================================================================
// F201 · R164 对 F192 (b) 的 5 个缺口 —— 分类器侧（缺口③④）
//
// 全部是「红」可复现的语义：修复前这些断言失败。真实上游不发生请求（httptest）。
// =============================================================================

// 缺口④-a：带 "is not allowed" 的 429 曾被判永久，实测默认重试配置下打满 8 次
// 调用、7 秒后进入 6 小时不重试 —— 方向完全反了：429 唯一正确的反应就是退避重试。
func TestF201RateLimitIsNotPermanent(t *testing.T) {
	// 关键：R164 的原文是「带有 is not allowed 的 429」。裸 429 从来就不在永久
	// 列表里（"status 429" 不匹配任何 marker），所以只有带上永久 marker 的 429
	// 才真正复现这个缺陷 —— 断言必须用这种文案，否则永远是假绿。
	for _, msg := range []string{
		`anthropic: status 429: {"type":"error","error":{"type":"rate_limit_error","message":"requests is not allowed at this time"}}`,
		`openai: status 429: unsupported_parameter is not allowed under rate limiting`,
		`anthropic: status 429: invalid_request_error: this is not allowed while throttled`,
		// 裸 429 也必须继续可重试（回归护栏）。
		`openai: status 429: rate_limit_exceeded`,
		`anthropic: status 429: too many requests`,
	} {
		if IsPermanentRequestError(errors.New(msg)) {
			t.Fatalf("429 必须可重试，不得判永久（修复前会 poison 6h）: %s", msg)
		}
		if IsThinkingModeRejected(errors.New(msg)) {
			t.Fatalf("429 不是 thinking 被拒，不得触发回退（会白打一次 API）: %s", msg)
		}
	}
}

// 缺口④-b：403 全被判永久。实测 "temporarily banned" 也 poison 6h。
func TestF201ForbiddenIsNotPermanent(t *testing.T) {
	for _, msg := range []string{
		"anthropic: status 403: forbidden",
		"openai: status 403: temporarily banned due to repeated violations",
		"anthropic: status 403: access temporarily banned",
	} {
		if IsPermanentRequestError(errors.New(msg)) {
			t.Fatalf("403 可能是临时封禁/网关拦截，不得判永久: %s", msg)
		}
	}
}

// 缺口④-c（回归护栏）：其余 4xx 必须仍然是永久 —— 修改不得把整个 4xx 族放开。
func TestF201Other4xxStayPermanent(t *testing.T) {
	for _, msg := range []string{
		"openai: status 400: unsupported_parameter: 'max_tokens'",
		`anthropic: status 400: {"type":"error","error":{"type":"invalid_request_error"}}`,
		"anthropic: status 401: unauthorized",
		"anthropic: status 404: model not found",
		"openai: status 422: unprocessable entity",
	} {
		if !IsPermanentRequestError(errors.New(msg)) {
			t.Fatalf("真正的请求错误必须仍是永久: %s", msg)
		}
	}
}

// 缺口③：不同措辞的 thinking 拒绝，修复前 permanent 判定成立但回退标志为 false，
// 于是直接进入 6 小时不重试 —— 一次都不尝试「不再断言」。
func TestF201ThinkingWordingVariantsTriggerFallback(t *testing.T) {
	for _, msg := range []string{
		"openai: reasoning_effort is not supported by this model",
		"anthropic: extended thinking is not available for this model",
		"google: Thinking is not enabled for this endpoint",
		"openai: thinking is not supported",
		"anthropic: reasoning is not enabled",
		// 无 status 前缀：OpenAI 把 200 体内的 error 抛成 "openai: <msg>"，
		// R164 指出这正是 321 次重试的路径。
		"openai: reasoning_effort is not supported",
		"extended thinking is not available",
	} {
		err := errors.New(msg)
		if !IsPermanentRequestError(err) {
			t.Fatalf("措辞变体应判永久（重发同字节无用）: %s", msg)
		}
		if !IsThinkingModeRejected(err) {
			t.Fatalf("措辞变体必须触发「不再断言 thinking」的回退，否则永不恢复: %s", msg)
		}
	}
}

// 缺口③的误判护栏：「not supported/not available」不得把与 thinking 无关的错误
// 提升为「thinking 被拒」，也不得把 5xx/408 变成永久。
func TestF201NoFalsePositivesOnUnrelatedWording(t *testing.T) {
	for _, msg := range []string{
		"openai: status 400: unsupported_parameter: temperature",
		"anthropic: model claude-x is not available",
		"openai: feature not supported for this organization",
		"anthropic: thinking budget calibration failed", // 提 thinking 但没有「不可用」词
	} {
		if IsThinkingModeRejected(errors.New(msg)) {
			t.Fatalf("与 thinking 模式无关的错误不得触发回退: %s", msg)
		}
	}
	// 5xx/408 提了 reasoning 也不能被判永久或触发回退（它们是传输层可重试）。
	for _, msg := range []string{
		"anthropic: status 503: reasoning backend is not available",
		"openai: status 502: extended thinking is not available",
		"anthropic: status 408: thinking service is not available",
	} {
		if IsPermanentRequestError(errors.New(msg)) {
			t.Fatalf("5xx/408 必须可重试，不能被措辞规则提升为永久: %s", msg)
		}
		if IsThinkingModeRejected(errors.New(msg)) {
			t.Fatalf("5xx/408 不得触发 thinking 回退: %s", msg)
		}
	}
}

// =============================================================================
// 缺口①②（适配器侧）：回退必须让请求体真的不同。
//
// R164 实测：profile 级 thinking_type=disabled 时，清空 req.Thinking 后请求体
// **逐字节相同**。这里直接比对 wire body。
// =============================================================================

// captureBodyWithReq 与 captureReq 相同，但允许带 Config 的 thinking/effort
// （即 profile 级配置），用于复现「profile 说 disabled」的场景。
func captureBodyWithReq(t *testing.T, cfg Config, req CompletionRequest, stub string, streaming bool) (string, map[string]any) {
	t.Helper()
	var raw []byte
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ = io.ReadAll(r.Body)
		w.Write([]byte(stub))
	}))
	defer srv.Close()
	cfg.BaseURL, cfg.APIKey, cfg.Model = srv.URL, "k", "m"
	p, err := NewProvider(cfg)
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	if streaming {
		collect(t, p, req)
	} else {
		if _, _, _, err := p.Complete(t.Context(), req); err != nil {
			t.Fatalf("Complete: %v", err)
		}
	}
	var m map[string]any
	if err := json.Unmarshal(raw, &m); err != nil {
		t.Fatalf("unmarshal: %v\n%s", err, raw)
	}
	return string(raw), m
}

const f201OpenAIStub = "data: {\"choices\":[{\"index\":0,\"delta\":{\"content\":\"ok\"}}]}\n\ndata: [DONE]\n\n"

// 缺口①：profile 级 thinking_type="disabled" 时，仅清空 req.Thinking 的「回退」
// 请求体与首次**逐字节相同**（这就是白烧一次调用的原因）。
func TestF201FallbackBodyMustDifferFromProfileDisabled(t *testing.T) {
	cfg := Config{Format: FormatOpenAI, ThinkingType: "disabled", ReasoningEffort: "max"}

	// 首次：compaction 断言 disabled。
	first, m1 := captureBodyWithReq(t, cfg, CompletionRequest{Thinking: "disabled", Messages: []Message{UserText("hi")}}, f201OpenAIStub, true)
	if thinkingType(m1) != "disabled" {
		t.Fatalf("首次应断言 disabled，got %q", thinkingType(m1))
	}

	// 修复前的「回退」：只清 req.Thinking → 回落到 profile 的 disabled。
	stale, _ := captureBodyWithReq(t, cfg, CompletionRequest{Thinking: "", Messages: []Message{UserText("hi")}}, f201OpenAIStub, true)
	if stale != first {
		t.Fatalf("前提变了：清空 override 后应与首次逐字节相同（R164 实测），实际不同\nfirst=%s\nstale=%s", first, stale)
	}

	// 修复后的回退：OmitThinking + OmitReasoningEffort。
	fixed, m3 := captureBodyWithReq(t, cfg, CompletionRequest{
		OmitThinking: true, OmitReasoningEffort: true, Messages: []Message{UserText("hi")},
	}, f201OpenAIStub, true)
	if fixed == first {
		t.Fatal("回退请求体仍然与首次逐字节相同 → 必然再次 400，只是白烧一次调用")
	}
	if _, ok := m3["thinking"]; ok {
		t.Fatalf("回退不得再发 thinking 字段，got %v", m3["thinking"])
	}
}

// 缺口②：reasoning_effort 永不被清空。生产错误文案自己写了
// "(including reasoning.effort=none)"，且生产 profile #4 是 effort=max。
func TestF201FallbackDropsReasoningEffort(t *testing.T) {
	for _, format := range []Format{FormatOpenAI, FormatAnthropic, FormatOpenAIResponses} {
		t.Run(string(format), func(t *testing.T) {
			cfg := Config{Format: format, ReasoningEffort: "max"}
			stub := f201OpenAIStub
			if format == FormatAnthropic {
				stub = "event: message_stop\ndata: {\"type\":\"message_stop\"}\n\n"
			}
			// 修复前：只清 thinking，effort 仍在请求体里。
			_, stale := captureBodyWithReq(t, cfg, CompletionRequest{Thinking: "", Messages: []Message{UserText("hi")}}, stub, true)
			if !strings.Contains(mustJSON(t, stale), "max") && format != FormatOpenAIResponses {
				t.Fatalf("%s: 前提变了：清空 thinking 后 effort=max 应仍在请求体", format)
			}
			// 修复后：effort 三种线格式都必须消失。
			raw, m := captureBodyWithReq(t, cfg, CompletionRequest{
				OmitThinking: true, OmitReasoningEffort: true, Messages: []Message{UserText("hi")},
			}, stub, true)
			switch format {
			case FormatOpenAI:
				if _, ok := m["reasoning_effort"]; ok {
					t.Fatalf("回退后不得再发 reasoning_effort: %s", raw)
				}
			case FormatAnthropic:
				if oc, ok := m["output_config"].(map[string]any); ok {
					if _, has := oc["effort"]; has {
						t.Fatalf("回退后不得再发 output_config.effort: %s", raw)
					}
				}
			case FormatOpenAIResponses:
				if r, ok := m["reasoning"].(map[string]any); ok {
					if _, has := r["effort"]; has {
						t.Fatalf("回退后不得再发 reasoning.effort: %s", raw)
					}
				}
			}
		})
	}
}

// 回归护栏：不使用回退标志时，profile 的 thinking/effort 仍照常生效。
func TestF201NormalPathStillHonoursProfile(t *testing.T) {
	cfg := Config{Format: FormatOpenAI, ThinkingType: "enabled", ReasoningEffort: "high"}
	_, m := captureBodyWithReq(t, cfg, CompletionRequest{Messages: []Message{UserText("hi")}}, f201OpenAIStub, true)
	if thinkingType(m) != "enabled" {
		t.Fatalf("thinking 应继承 profile: %v", m["thinking"])
	}
	if m["reasoning_effort"] != "high" {
		t.Fatalf("effort 应继承 profile: %v", m["reasoning_effort"])
	}
}