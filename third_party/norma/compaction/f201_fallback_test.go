package compaction

import (
	"context"
	"errors"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// =============================================================================
// F201 · R164 缺口①②：summarizer 回退必须真的改变请求，而不只是清空 override。
//
// 修复前 streamSummary 的回退只做 req.Thinking=""；当 profile 自己就有
// thinking_type/reasoning_effort 时，适配器回落到 profile 值 → 请求体逐字节相同。
// 这里断言的是 CompletionRequest 上可观测的语义：回退那次必须带上 omit 标志。
// =============================================================================

// 红：修复前回退只设 Thinking=""，OmitThinking/OmitReasoningEffort 恒为 false。
func TestF201SummarizerFallbackOmitsModeAndEffort(t *testing.T) {
	quietLog(t)
	prov := &countingSummarizerProvider{fail: func(_ int, req llm.CompletionRequest) error {
		if req.Thinking == "disabled" && !req.OmitThinking {
			return errF192Production()
		}
		return nil
	}}
	sum := ProviderSummarizer(prov, 0, false)
	if _, err := sum(context.Background(), summarizerMsgs()); err != nil {
		t.Fatalf("回退后应当成功，got %v", err)
	}
	if prov.n() != 2 {
		t.Fatalf("应恰好 2 次调用，got %d", prov.n())
	}
	if !prov.calls[1].OmitThinking {
		t.Fatal("回退那次必须 OmitThinking=true，否则适配器回落到 profile 的 thinking_type（R164：请求体逐字节相同）")
	}
	if !prov.calls[1].OmitReasoningEffort {
		t.Fatal("回退那次必须 OmitReasoningEffort=true；生产错误文案点名 (including reasoning.effort=none)")
	}
	if prov.calls[0].OmitThinking || prov.calls[0].OmitReasoningEffort {
		t.Fatal("首次调用不得带 omit 标志（仍应优先断言 disabled）")
	}
}

// 绿（不破坏正常路径）：健康模型只调 1 次，且两次标志都为 false。
func TestF201SummarizerHealthyPathUnaffected(t *testing.T) {
	quietLog(t)
	prov := &countingSummarizerProvider{}
	sum := ProviderSummarizer(prov, 0, false)
	if _, err := sum(context.Background(), summarizerMsgs()); err != nil {
		t.Fatalf("健康模型必须成功，got %v", err)
	}
	if prov.n() != 1 {
		t.Fatalf("健康路径应 1 次调用，got %d", prov.n())
	}
	if prov.calls[0].OmitThinking || prov.calls[0].OmitReasoningEffort {
		t.Fatal("健康路径不得带 omit 标志")
	}
}

// 缺口③：措辞变体必须触发回退（修复前 permanent=true 但 fallback=false → 直接 poison）。
func TestF201SummarizerFallbackOnWordingVariants(t *testing.T) {
	for _, msg := range []string{
		"openai: reasoning_effort is not supported by this model",
		"anthropic: extended thinking is not available for this model",
		"google: Thinking is not enabled for this endpoint",
	} {
		t.Run(msg, func(t *testing.T) {
			quietLog(t)
			prov := &countingSummarizerProvider{fail: func(_ int, req llm.CompletionRequest) error {
				if !req.OmitThinking {
					return errors.New(msg)
				}
				return nil
			}}
			sum := ProviderSummarizer(prov, 0, false)
			if _, err := sum(context.Background(), summarizerMsgs()); err != nil {
				t.Fatalf("措辞变体必须能触发回退并恢复，got %v", err)
			}
			if prov.n() != 2 {
				t.Fatalf("应 2 次调用（先断言、后回退），got %d", prov.n())
			}
		})
	}
}

// 缺口④：429 不再判永久，因此 summarizer 必须继续按瞬时重试（而非直接放弃）。
func TestF201SummarizerRetries429EvenWithNotAllowed(t *testing.T) {
	quietLog(t)
	rateLimited := errors.New(`anthropic: status 429: {"type":"error","error":{"type":"rate_limit_error","message":"concurrent requests are not allowed"}}`)
	prov := &countingSummarizerProvider{fail: func(call int, _ llm.CompletionRequest) error {
		if call == 1 {
			return rateLimited
		}
		return nil
	}}
	sum := ProviderSummarizer(prov, 0, false)
	if _, err := sum(context.Background(), summarizerMsgs()); err != nil {
		t.Fatalf("429 后应重试成功，got %v", err)
	}
	if prov.n() != 2 {
		t.Fatalf("429 必须重试（期望 2 次，实际 %d）", prov.n())
	}
	// 而且不得为此触发 thinking 回退（那会白改请求语义）。
	if prov.calls[1].OmitThinking || prov.calls[1].OmitReasoningEffort {
		t.Fatal("429 不是 thinking 被拒，不得触发回退")
	}
}