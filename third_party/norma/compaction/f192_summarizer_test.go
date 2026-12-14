package compaction

import (
	"context"
	"errors"
	"io"
	"iter"
	"log"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// F192 · summarizer 侧的红/绿实证。
//
// ProviderSummarizer 的 streamSummary 修复前把「非 overflow」一律当瞬时错误，重试
// maxStreamingRetries 次；对「模型要求 adaptive thinking」这种永久不兼容，重试只是
// 空烧配额（生产 36 分钟 321 次 status 400）。

type countingSummarizerProvider struct {
	mu    sync.Mutex
	calls []llm.CompletionRequest
	fail  func(call int, req llm.CompletionRequest) error
}

func (p *countingSummarizerProvider) record(req llm.CompletionRequest) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, req)
	return len(p.calls)
}

func (p *countingSummarizerProvider) n() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

func errF192Production() error {
	return errors.New(`anthropic: status 400: {"type":"error","error":{"type":"invalid_request_error","message":"invalid params, model \"MiniMax-M3.1-Flash\" requires adaptive thinking; thinking.type=\"disabled\" (including reasoning.effort=none) is not allowed (2013)"}}`)
}

func (p *countingSummarizerProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		call := p.record(req)
		if p.fail != nil {
			if err := p.fail(call, req); err != nil {
				yield(llm.StreamEvent{}, err)
				return
			}
		}
		if !yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "<summary>ok</summary>"}, nil) {
			return
		}
		yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "end_turn"}, nil)
	}
}

func (p *countingSummarizerProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	call := p.record(req)
	if p.fail != nil {
		if err := p.fail(call, req); err != nil {
			return llm.Message{}, "", llm.Usage{}, err
		}
	}
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("<summary>ok</summary>")}}, "end_turn", llm.Usage{}, nil
}

func quietLog(t *testing.T) *strings.Builder {
	t.Helper()
	var sb strings.Builder
	old, flags := log.Writer(), log.Flags()
	log.SetOutput(io.MultiWriter(&sb))
	log.SetFlags(0)
	t.Cleanup(func() { log.SetOutput(old); log.SetFlags(flags) })
	return &sb
}

func summarizerMsgs() []llm.Message {
	return []llm.Message{llm.UserText("q1"), {Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("a1")}}}
}

// 红：修复前 streamSummary 对永久 400 仍会重试 maxStreamingRetries 次。
// 绿：(b) 先允许一次「不再断言 thinking」的重试，若仍被拒则立刻放弃。
func TestF192SummarizerStopsOnPermanentRejection(t *testing.T) {
	quietLog(t)
	prov := &countingSummarizerProvider{fail: func(int, llm.CompletionRequest) error {
		return errF192Production() // 无论怎么调都拒（模拟怎么配都不兼容）
	}}
	sum := ProviderSummarizer(prov, 0, false)
	if _, err := sum(context.Background(), summarizerMsgs()); err == nil {
		t.Fatal("永久不兼容必须返回错误，不能假装成功")
	}
	// 第 1 次 thinking=disabled；第 2 次清空后仍 400 → 放弃。绝不能是 3 次以上。
	if prov.n() != 2 {
		t.Fatalf("永久失败只允许 1 次回退重试（共 2 次调用），实际 %d 次；修复前会打满 maxStreamingRetries(%d) 次",
			prov.n(), maxStreamingRetries)
	}
	if prov.calls[0].Thinking != "disabled" {
		t.Fatalf("首次仍应偏好 disabled，got %q", prov.calls[0].Thinking)
	}
	if prov.calls[1].Thinking != "" {
		t.Fatalf("回退那次必须不再断言 thinking，got %q", prov.calls[1].Thinking)
	}
}

// 绿：只拒绝 disabled、接受「不断言」的环境（就是生产的 MiniMax）必须成功。
func TestF192SummarizerRecoversWhenThinkingNotAsserted(t *testing.T) {
	quietLog(t)
	prov := &countingSummarizerProvider{fail: func(_ int, req llm.CompletionRequest) error {
		if req.Thinking == "disabled" {
			return errF192Production()
		}
		return nil
	}}
	sum := ProviderSummarizer(prov, 0, false)
	out, err := sum(context.Background(), summarizerMsgs())
	if err != nil {
		t.Fatalf("不再断言 thinking 后应当成功，got %v", err)
	}
	if out == "" {
		t.Fatal("必须拿到摘要正文")
	}
	if prov.n() != 2 {
		t.Fatalf("应恰好 2 次调用，got %d", prov.n())
	}
}

// 绿（不破坏正常 compaction）：兼容模型下一次成功、thinking 仍为 disabled。
func TestF192SummarizerHealthyModelStillWorks(t *testing.T) {
	quietLog(t)
	prov := &countingSummarizerProvider{}
	sum := ProviderSummarizer(prov, 0, false)
	out, err := sum(context.Background(), summarizerMsgs())
	if err != nil {
		t.Fatalf("健康模型必须成功，got %v", err)
	}
	if out == "" {
		t.Fatal("必须拿到摘要正文")
	}
	if prov.n() != 1 {
		t.Fatalf("健康路径应恰好 1 次调用，got %d", prov.n())
	}
	if prov.calls[0].Thinking != "disabled" {
		t.Fatalf("摘要仍应偏好 thinking=disabled，got %q", prov.calls[0].Thinking)
	}
}

// 绿（不破坏瞬时重试）：429 必须仍然重试。
func TestF192SummarizerRetriesTransient(t *testing.T) {
	quietLog(t)
	prov := &countingSummarizerProvider{fail: func(call int, _ llm.CompletionRequest) error {
		if call == 1 {
			return errors.New("anthropic: status 429: rate_limit_error")
		}
		return nil
	}}
	sum := ProviderSummarizer(prov, 0, false)
	if _, err := sum(context.Background(), summarizerMsgs()); err != nil {
		t.Fatalf("429 后应重试成功，got %v", err)
	}
	if prov.n() != 2 {
		t.Fatalf("瞬时错误必须重试（期望 2 次，实际 %d）", prov.n())
	}
}

// 绿（不破坏 PTL）：overflow 仍交给调用方截断，不消耗流式重试、也不触发 thinking 回退。
func TestF192SummarizerOverflowStillTruncates(t *testing.T) {
	quietLog(t)
	prov := &countingSummarizerProvider{fail: func(int, llm.CompletionRequest) error {
		return errors.New("anthropic: status 400: prompt is too long")
	}}
	sum := ProviderSummarizer(prov, 0, false)
	if _, err := sum(context.Background(), summarizerMsgs()); err == nil {
		t.Fatal("overflow 必须最终返回错误（让上层截断）")
	}
	// overflow 走 truncateHeadForPTLRetry；thinking 从未被断言改变。
	seen := map[string]bool{}
	for _, c := range prov.calls {
		seen[c.Thinking] = true
	}
	if !seen["disabled"] {
		t.Fatalf("overflow 路径不应清空 thinking，实际见过的 thinking=%v", seen)
	}
	if seen[""] {
		t.Fatal("overflow 不是 thinking 被拒，不得触发 (b) 回退")
	}
}