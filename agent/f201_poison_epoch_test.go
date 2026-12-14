package agent

import (
	"context"
	"errors"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// =============================================================================
// F201 · R164 缺口⑤：换 profile 不能解除 block 的永久抑制。
//
// R164 实测：把任务换到可用的假上游后，compactor 仍然 **0 次调用**，整段 6h TTL
// 都在失明。ALERT 日志让运维去改配置，改完不生效 —— 这正是最需要它生效的时刻。
// =============================================================================

// epochProvider 是可切换上游的假 provider：epoch 变化代表换了 profile。
type epochProvider struct {
	*countingProvider
	epoch string
}

func (p *epochProvider) FailoverEpoch() string { return p.epoch }

// 红：修复前 poison 只按 signature 记，换 profile 后仍 0 次调用。
func TestF201SwitchingProfileClearsPoison(t *testing.T) {
	silenceLog(t)
	// 与 thinking 无关的永久 400：每轮恰好 1 次调用，计数可直接读。
	permanent := errors.New("openai: status 400: unsupported_parameter: temperature")
	prov := &epochProvider{
		countingProvider: &countingProvider{fail: func(int, llm.CompletionRequest) error {
			return permanent
		}},
		epoch: "chain:4:rev1",
	}
	c, ts, g, nodeByID, cvers, hot, b := testCompactorFixture(t, prov)
	c.prov = prov // 让 compactor 用带 epoch 的 provider
	ctx := context.Background()

	if stop := c.foldBlock(ctx, ts, g, b, nodeByID, cvers, 1, hot); stop {
		t.Fatal("不得要求停止整轮")
	}
	if prov.n() != 1 {
		t.Fatalf("首轮应 1 次调用，got %d", prov.n())
	}
	// 同一 profile 再来一轮：必须仍被抑制。
	if stop := c.foldBlock(ctx, ts, g, b, nodeByID, cvers, 2, hot); stop {
		t.Fatal("不得要求停止整轮")
	}
	if prov.n() != 1 {
		t.Fatalf("同一上游必须被抑制（实际 %d 次）", prov.n())
	}

	// 换成另一个 profile（epoch 变）→ 必须立刻重新尝试，而不是等 6 小时。
	prov.epoch = "chain:9:rev2"
	prov.fail = nil // 新上游可用
	if stop := c.foldBlock(ctx, ts, g, b, nodeByID, cvers, 3, hot); stop {
		t.Fatal("不得要求停止整轮")
	}
	if prov.n() != 2 {
		t.Fatalf("换 profile 后必须重新尝试一次（R164：修复前恒为 0 次、6h 失明），实际调用 %d 次", prov.n())
	}
}

// 回归护栏：provider 不暴露 epoch（""）时，行为与修复前一致 —— 仍按 TTL 抑制。
// 否则任意假 provider/自定义适配器都会失去 F192 防重发保护。
func TestF201UnknownEpochKeepsTTLSuppression(t *testing.T) {
	silenceLog(t)
	permanent := errors.New("openai: status 400: unsupported_parameter: temperature")
	prov := &countingProvider{fail: func(int, llm.CompletionRequest) error {
		return permanent
	}}
	c, ts, g, nodeByID, cvers, hot, b := testCompactorFixture(t, prov)
	ctx := context.Background()

	if stop := c.foldBlock(ctx, ts, g, b, nodeByID, cvers, 1, hot); stop {
		t.Fatal("不得要求停止整轮")
	}
	for round := 2; round <= 4; round++ {
		if stop := c.foldBlock(ctx, ts, g, b, nodeByID, cvers, round, hot); stop {
			t.Fatalf("第 %d 轮不得停止整轮", round)
		}
	}
	if prov.n() != 1 {
		t.Fatalf("无 epoch 时必须沿用 TTL 抑制（应恒为 1 次，实际 %d）", prov.n())
	}
}

// 缺口⑤-补充：epoch 相同（同一 profile 重试）不得解除抑制 —— 否则修复会把
// F192 的防重发保护整个废掉。
func TestF201SameEpochStaysPoisoned(t *testing.T) {
	silenceLog(t)
	permanent := errors.New("openai: status 400: unsupported_parameter: temperature")
	prov := &epochProvider{
		countingProvider: &countingProvider{fail: func(int, llm.CompletionRequest) error {
			return permanent
		}},
		epoch: "global",
	}
	c, ts, g, nodeByID, cvers, hot, b := testCompactorFixture(t, prov)
	c.prov = prov
	ctx := context.Background()

	for round := 1; round <= 3; round++ {
		if stop := c.foldBlock(ctx, ts, g, b, nodeByID, cvers, round, hot); stop {
			t.Fatalf("第 %d 轮不得停止整轮", round)
		}
	}
	if prov.n() != 1 {
		t.Fatalf("epoch 未变时必须保持抑制（应恒为 1 次，实际 %d）", prov.n())
	}
}