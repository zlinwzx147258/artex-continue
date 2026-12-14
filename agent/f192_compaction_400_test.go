package agent

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"log"
	"strings"
	"sync"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// =============================================================================
// F192 · compaction 400 死循环的红/绿实证
//
// 生产实测（ARTEX/data/startup-b13.log）：
//	compaction 总数 332 / status 400 = 321
//	23:30、23:44、23:55、00:05 各 80 条，同一批 block（exp=12）反复重发
//	最后一刷 00:05:42，错误是：
//	  "model \"MiniMax-M3.1-Flash\" requires adaptive thinking;
//	   thinking.type=\"disabled\" ... is not allowed (2013)"
//
// 根因：compaction 请求硬编码 Thinking="disabled"，该模型不接受；而每 60s 的
// cooldown 到期后又用同样的 signature 重压同一批 block → 永不收敛。
//
// 这里断言的是「修复语义」而不是日志：同一个永久失败的 block，第 2 轮起不得
// 再产生 LLM 调用；而瞬时错误和正常模型必须仍然工作。
// =============================================================================

// countingProvider 记录每次调用，并按脚本返回错误或内容。它同时实现 Complete
// 和 Stream —— compaction 的 compress 走 Complete，summarizer 走 Stream。
type countingProvider struct {
	mu    sync.Mutex
	calls []llm.CompletionRequest
	fail  func(call int, req llm.CompletionRequest) error
}

func (p *countingProvider) record(req llm.CompletionRequest) int {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.calls = append(p.calls, req)
	return len(p.calls)
}

func (p *countingProvider) n() int {
	p.mu.Lock()
	defer p.mu.Unlock()
	return len(p.calls)
}

func (p *countingProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	call := p.record(req)
	if p.fail != nil {
		if err := p.fail(call, req); err != nil {
			return llm.Message{}, "", llm.Usage{}, err
		}
	}
	body := "digest body " + fmt.Sprint(call)
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock(body)}}, "end_turn", llm.Usage{}, nil
}

func (p *countingProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		call := p.record(req)
		if p.fail != nil {
			if err := p.fail(call, req); err != nil {
				yield(llm.StreamEvent{}, err)
				return
			}
		}
		if !yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "streamed " + fmt.Sprint(call)}, nil) {
			return
		}
		yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "end_turn"}, nil)
	}
}

// errF192Production 是生产日志里那句 400 的逐字复刻。
func errF192Production() error {
	return errors.New(`anthropic: status 400: {"type":"error","error":{"type":"invalid_request_error","message":"invalid params, model \"MiniMax-M3.1-Flash\" requires adaptive thinking; thinking.type=\"disabled\" (including reasoning.effort=none) is not allowed (2013)"}}`)
}

// testCompactorFixture builds a real store + cold block.
func testCompactorFixture(t *testing.T, prov llm.Provider) (*Compactor, *db.ExplorationStore, *coldGraph, map[int64]*db.Node, map[int64]int, map[int64]bool, block) {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		f178DBUnavailable(t, err)
	}
	d, err := db.Open(dsn)
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _ = d.Close() })
	task, err := d.CreateTaskWithOptions("f192 compaction 400", "f192", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	ts := d.Exploration(task.ExplorationID)

	intentID, facts := mkColdPair(t, ts, "F192")
	g, nodeByID, err := loadColdGraph(ts)
	if err != nil {
		t.Fatal(err)
	}
	cvers, err := ts.ContentVersions()
	if err != nil {
		t.Fatal(err)
	}
	hot := g.hotSet()
	b := block{Members: []int64{facts[0], facts[1]}, Anchors: []int64{intentID}}
	return NewCompactor(prov, "test-model"), ts, g, nodeByID, cvers, hot, b
}

// silenceLog 包裹 log 输出，避免测试把 F192 的告警刷进 CI 日志，同时保留内容供断言。
func silenceLog(t *testing.T) *strings.Builder {
	t.Helper()
	var sb strings.Builder
	old, oldFlags := log.Writer(), log.Flags()
	log.SetOutput(io.MultiWriter(&sb))
	log.SetFlags(0)
	t.Cleanup(func() {
		log.SetOutput(old)
		log.SetFlags(oldFlags)
	})
	return &sb
}

// 红：修复前 foldBlock 把 400 当作普通错误返回 false，下一轮 cooldown 到期后
// 会用**完全相同的 signature** 再压一次 → 无限重试。绿：同一 signature 的第二次
// 及以后不再产生 LLM 调用。
func TestF192Permanent400IsNotRetriedOnIdenticalBlock(t *testing.T) {
	logs := silenceLog(t)
	prov := &countingProvider{fail: func(int, llm.CompletionRequest) error { return errF192Production() }}
	c, ts, g, nodeByID, cvers, hot, b := testCompactorFixture(t, prov)
	ctx := context.Background()

	// 第一轮：真实调用 LLM 并失败。注意 (b) 会先贡献一次「不再断言 thinking」的重试，
	// 所以一轮内是 2 次调用（disabled + 空），之后才登记为永久失败。
	if stop := c.foldBlock(ctx, ts, g, b, nodeByID, cvers, 1, hot); stop {
		t.Fatal("永久失败不是 commit 失败，不得要求整轮停止")
	}
	if prov.n() != 2 {
		t.Fatalf("首轮应为「disabled」+「不再断言」共 2 次调用，got %d", prov.n())
	}
	if prov.calls[0].Thinking != "disabled" || prov.calls[1].Thinking != "" {
		t.Fatalf("首轮应是先 disabled 后空: %q, %q", prov.calls[0].Thinking, prov.calls[1].Thinking)
	}

	// 第 2..5 轮：cooldown 到期后的每一次重压，都必须被 poison 记录挡掉。
	for round := 2; round <= 5; round++ {
		if stop := c.foldBlock(ctx, ts, g, b, nodeByID, cvers, round, hot); stop {
			t.Fatalf("第 %d 轮：被抑制的 block 不得要求停止整轮", round)
		}
	}
	if got := prov.n(); got != 2 {
		t.Fatalf("红/绿：永久失败的同一 block 只允许首轮那 2 次调用，后续 4 轮必须 0 次，实际共 %d 次（修复前每轮再打、无限重复 → 生产 321 次）", got)
	}
	// 可观测量：必须留下一条醒目、可 grep 的告警（F192 (c)）。
	if !strings.Contains(logs.String(), "PERMANENT-FAILURE") {
		t.Fatalf("必须打出一条可 grep 的永久失败告警，实际日志：\n%s", logs.String())
	}
	if !strings.Contains(logs.String(), "adaptive thinking") {
		t.Fatalf("告警必须保留原始错误原因（本次是 adaptive thinking），实际日志：\n%s", logs.String())
	}
}

// 绿：block 内容变了（成员 summary 改动 → content_version 变化 → signature 变）必须
// 重新尝试，否则「永久失败」会变成永久失明，provider 修好后也永远压不了这组。
func TestF192ChangedBlockIsRetriedAfterPermanentFailure(t *testing.T) {
	silenceLog(t)
	// 刻意用一个与 thinking 无关的永久 400：这样不会触发 (b) 的「清空 thinking」再试，
	// 每轮恰好 1 次调用，计数可直接读。
	permanent := errors.New("openai: status 400: unsupported_parameter: temperature")
	prov := &countingProvider{fail: func(int, llm.CompletionRequest) error { return permanent }}
	c, ts, g, nodeByID, cvers, hot, b := testCompactorFixture(t, prov)
	ctx := context.Background()

	if stop := c.foldBlock(ctx, ts, g, b, nodeByID, cvers, 1, hot); stop {
		t.Fatal("不得要求停止整轮")
	}
	if prov.n() != 1 {
		t.Fatalf("首轮应恰好 1 次调用，got %d", prov.n())
	}
	// 同一 signature 再来一轮 → 必须被抑制。
	if stop := c.foldBlock(ctx, ts, g, b, nodeByID, cvers, 2, hot); stop {
		t.Fatal("不得要求停止整轮")
	}
	if prov.n() != 1 {
		t.Fatalf("同一 signature 必须被抑制（实际 %d 次）", prov.n())
	}
	// 改掉成员的 content_version → signature 变（等价于该节点 summary/state 被
	// 编辑后 store 提升 content_version；这里直接在版本映射上体现，避免依赖具体
	// 的写库入口）。
	newCvers := make(map[int64]int, len(cvers))
	for k, v := range cvers {
		newCvers[k] = v
	}
	newCvers[b.Members[0]]++
	if blockSignature(b, newCvers) == blockSignature(b, cvers) {
		t.Fatal("内容版本变化必须改变 block signature（否则永久失败会变成永久失明）")
	}
	if stop := c.foldBlock(ctx, ts, g, b, nodeByID, newCvers, 3, hot); stop {
		t.Fatal("内容变化后不得要求停止整轮")
	}
	if prov.n() != 2 {
		t.Fatalf("内容变化后必须重新尝试（期望 2 次，实际 %d）", prov.n())
	}
}

// 绿（不破坏正常 compaction）：兼容模型下，连续多轮都必须正常折叠。
func TestF192HealthyModelStillCompacts(t *testing.T) {
	silenceLog(t)
	prov := &countingProvider{}
	c, ts, g, nodeByID, cvers, hot, b := testCompactorFixture(t, prov)
	if stop := c.foldBlock(context.Background(), ts, g, b, nodeByID, cvers, 1, hot); stop {
		t.Fatal("健康折叠不得返回 true")
	}
	covered, err := ts.CoveredMembers()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range b.Members {
		if _, ok := covered[m]; !ok {
			t.Fatalf("健康模型下成员 %d 未折叠", m)
		}
	}
	if prov.n() != 1 {
		t.Fatalf("健康折叠应恰好 1 次 LLM 调用，got %d", prov.n())
	}
	// 请求里仍然请求 thinking disabled（偏好保留），且未被误判为永久失败。
	if got := prov.calls[0].Thinking; got != "disabled" {
		t.Fatalf("压缩请求仍应偏好 thinking=disabled，got %q", got)
	}
}

// 绿（不破坏瞬时重试）：429/503 这类瞬时错误不得被 poison 掉，下一轮必须继续尝试。
func TestF192TransientErrorStillRetriesNextRound(t *testing.T) {
	silenceLog(t)
	prov := &countingProvider{fail: func(call int, _ llm.CompletionRequest) error {
		if call == 1 {
			return errors.New("anthropic: status 503: overloaded_error")
		}
		return nil
	}}
	c, ts, g, nodeByID, cvers, hot, b := testCompactorFixture(t, prov)
	ctx := context.Background()
	if stop := c.foldBlock(ctx, ts, g, b, nodeByID, cvers, 1, hot); stop {
		t.Fatal("瞬时失败不得要求停止整轮")
	}
	if stop := c.foldBlock(ctx, ts, g, b, nodeByID, cvers, 2, hot); stop {
		t.Fatal("重试轮不得要求停止整轮")
	}
	if prov.n() != 2 {
		t.Fatalf("瞬时错误必须在下一轮重试（实际 %d 次，期望 2）", prov.n())
	}
	covered, err := ts.CoveredMembers()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := covered[b.Members[0]]; !ok {
		t.Fatal("瞬时错误恢复后必须真的折叠成功")
	}
}

// (b) 实证：模型拒绝 thinking=disabled 时，compress 必须清掉该断言并只重试一次，
// 第二次请求的 Thinking 为空（→ 适配器省略字段 → provider 用自身默认 adaptive）。
func TestF192ThinkingRejectionRetriesOnceWithoutAssertingMode(t *testing.T) {
	silenceLog(t)
	prov := &countingProvider{fail: func(call int, req llm.CompletionRequest) error {
		if req.Thinking == "disabled" {
			return errF192Production()
		}
		return nil // 不再断言 thinking → 模型接受
	}}
	c, ts, g, nodeByID, _, _, b := testCompactorFixture(t, prov)
	_ = ts
	body, err := c.compress(context.Background(), g, b, nodeByID)
	if err != nil {
		t.Fatalf("(b) 回退后应当成功，got %v", err)
	}
	if body == "" {
		t.Fatal("回退后必须拿到 body")
	}
	if prov.n() != 2 {
		t.Fatalf("thinking 被拒时应恰好重试一次（实际 %d 次）", prov.n())
	}
	if prov.calls[0].Thinking != "disabled" {
		t.Fatalf("第一次必须仍偏好 disabled，got %q", prov.calls[0].Thinking)
	}
	if prov.calls[1].Thinking != "" {
		t.Fatalf("第二次必须不再断言 thinking 模式（期望空，got %q）", prov.calls[1].Thinking)
	}
}

// (b) 反例：与 thinking 无关的 400 不得触发「清空 thinking 再试一次」——那只是白打
// 一次 API，并且会掩盖真实配置错误。
func TestF192Unrelated400DoesNotTriggerThinkingFallback(t *testing.T) {
	silenceLog(t)
	prov := &countingProvider{fail: func(int, llm.CompletionRequest) error {
		return errors.New("openai: status 400: unsupported_parameter: temperature")
	}}
	c, _, g, nodeByID, _, _, b := testCompactorFixture(t, prov)
	if _, err := c.compress(context.Background(), g, b, nodeByID); err == nil {
		t.Fatal("与 thinking 无关的 400 必须原样失败")
	}
	if prov.n() != 1 {
		t.Fatalf("不得为无关 400 多打一次 API（实际 %d 次，期望 1）", prov.n())
	}
}