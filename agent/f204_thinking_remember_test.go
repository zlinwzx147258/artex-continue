package agent

import (
	"context"
	"errors"
	"iter"
	"sync"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// =============================================================================
// F204 · 问题 1：`thinking=disabled rejected` 每次 compaction 都先失败一次
//
// 生产实测（startup-b15.log）：
//
//	thinking=disabled rejected = 127 次，覆盖 33 个不同 block，每个 block 最多 5 轮
//	[compaction] compress ... empty body from model = 90 次（全部 exp=12）
//	previously failed permanently（poison 命中日志）= 0 次  ← poison 从未被读到
//
// 根因不是 poison 的 key 算错（blockSignature 确实按成员 id+content_version 算），
// 而是 **poison 根本走不到**：
//
//	compress() 的 (b) 回退「清空 thinking 后只重试一次」。该模型 MiniMax-M3.1-Flash
//	要求 adaptive thinking，profile 里 reasoning_effort=max 也被 omit 掉；上游对这种
//	请求返回 200 + 空 content（不是错误）。compressWith 把它转成
//	"empty body from model"，而 foldBlock 只 poison `IsPermanentRequestError` 为真的
//	错误 —— "empty body from model" 不含任何 400/permanent 标记，于是既不 poison、
//	也不升级，只是 `return false` 等下一轮 cooldown 再压一次。
//
// 所以每一轮、每一个 block 都会重新付一次「先发 disabled → 被 400 → 再发一次」的
// 学费：33 block × 最多 5 轮 + 若干 = 127 次。poison 的判定条件本身是对的，是
// **这条失败路径没有进入判定**。
//
// 修法（c 的强化版）：把「该上游拒绝 thinking=disabled」记成**进程级、按 provider
// 身份**的记忆，第一次失败就把该 provider 标记为"必须 omit thinking"，之后 compress
// 直接发 omit 请求，不再先撞一次 400。
// =============================================================================

// thinkingRejectingProvider 模拟 MiniMax-M3.1-Flash：只要请求断言了
// thinking（omit 之外的任何值，含 "disabled"）就 400；omit 掉才返回正常 body。
// emptyOnOK 复刻生产里那个更坏的形态：omit 后返回 200 + 空 content。
type thinkingRejectingProvider struct {
	mu        sync.Mutex
	calls     []llm.CompletionRequest
	emptyOnOK bool
}

func (p *thinkingRejectingProvider) record(req llm.CompletionRequest) {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, req)
}

func (p *thinkingRejectingProvider) assertedThinking() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	c := 0
	for _, r := range p.calls {
		if r.Thinking != "" && !r.OmitThinking {
			c++
		}
	}
	return c
}

func errF204Production() error {
	return errors.New(`anthropic: status 400: {"type":"error","error":{"type":"invalid_request_error","message":"invalid params, model \"MiniMax-M3.1-Flash\" requires adaptive thinking; thinking.type=\"disabled\" (including reasoning.effort=none) is not allowed (2013)"}}`)
}

func (p *thinkingRejectingProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.record(req)
	if !req.OmitThinking && req.Thinking != "" {
		return llm.Message{}, "", llm.Usage{}, errF204Production()
	}
	if p.emptyOnOK {
		return llm.Message{Role: llm.RoleAssistant, Content: nil}, "end_turn", llm.Usage{}, nil
	}
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("body")}}, "end_turn", llm.Usage{}, nil
}

func (p *thinkingRejectingProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		p.record(req)
		if !req.OmitThinking && req.Thinking != "" {
			yield(llm.StreamEvent{}, errF204Production())
			return
		}
		if !yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "body"}, nil) {
			return
		}
		yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "end_turn"}, nil)
	}
}

// 红：修复前，同一个 provider 上每压一个 block 都要先撞一次 400。
// 绿：第一个 block 学会「这个上游拒绝 thinking」后，后续 block 直接发 omit 请求。
func TestF204ThinkingRejectionRememberedPerProvider(t *testing.T) {
	silenceLog(t)
	prov := &thinkingRejectingProvider{}
	c, ts, g, nodeByID, cvers, hot, b := testCompactorFixture(t, prov)
	ctx := context.Background()

	if stop := c.foldBlock(ctx, ts, g, b, nodeByID, cvers, 1, hot); stop {
		t.Fatal("首个 block 成功折叠，不应要求停止整轮")
	}
	if got := prov.assertedThinking(); got != 1 {
		t.Fatalf("第一个 block 应当只撞一次 400（学习成本），实际断言 thinking 的调用 %d 次", got)
	}

	for i := 0; i < 2; i++ {
		intentID, facts := mkColdPair(t, ts, "F204-"+string(rune('x'+i)))
		g2, nb2, err := loadColdGraph(ts)
		if err != nil {
			t.Fatal(err)
		}
		cv2, err := ts.ContentVersions()
		if err != nil {
			t.Fatal(err)
		}
		b2 := block{Members: facts, Anchors: []int64{intentID}}
		if stop := c.foldBlock(ctx, ts, g2, b2, nb2, cv2, 1, g2.hotSet()); stop {
			t.Fatalf("第 %d 个后续 block 不应要求停止整轮", i+2)
		}
	}
	if got := prov.assertedThinking(); got != 1 {
		t.Fatalf("红/绿：同一 provider 只允许在第一个 block 上撞一次 400；"+
			"后续 block 必须以 omit 直发。实际断言 thinking 的调用 %d 次（生产 127 次）", got)
	}
}

// 绿（不破坏正常路径）：健康 provider 只调 1 次，且**仍然断言 disabled**。
func TestF204HealthyProviderStillAssertsDisabled(t *testing.T) {
	silenceLog(t)
	prov := &countingProvider{}
	c, ts, g, nodeByID, cvers, hot, b := testCompactorFixture(t, prov)
	if stop := c.foldBlock(context.Background(), ts, g, b, nodeByID, cvers, 1, hot); stop {
		t.Fatal("健康路径不应要求停止整轮")
	}
	if prov.n() != 1 {
		t.Fatalf("健康路径应 1 次调用，got %d", prov.n())
	}
	if prov.calls[0].Thinking != "disabled" || prov.calls[0].OmitThinking {
		t.Fatalf("健康路径必须仍以 thinking=disabled 发起：%+v", prov.calls[0])
	}
}

// 空 body 不得被当作「上游接受 disabled」的证据：生产里 90 次空响应正是这条路径。
func TestF204EmptyBodyAfterFallbackStillRemembers(t *testing.T) {
	silenceLog(t)
	prov := &thinkingRejectingProvider{emptyOnOK: true}
	c, ts, g, nodeByID, cvers, hot, b := testCompactorFixture(t, prov)
	ctx := context.Background()

	for i := 0; i < 3; i++ {
		_ = c.foldBlock(ctx, ts, g, b, nodeByID, cvers, i+1, hot)
	}
	if got := prov.assertedThinking(); got != 1 {
		t.Fatalf("即便回退后的响应是空 body，也只允许撞一次 400；实际 %d 次", got)
	}
}

var _ = db.KindFact