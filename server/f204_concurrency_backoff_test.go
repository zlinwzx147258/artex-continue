package server

import (
	"errors"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// =============================================================================
// F204 · 问题 2：gateway_concurrency_limit 145 次，退避 750ms 固定
//
// 生产实测：
//
//	startup-b15.log: gateway_concurrency_limit = 145（05 点 108 / 06 点 26 / 07 点 11）
//	startup-b16.log: 20 分钟内 116+ 次，仍在增长
//	错误正文: openai-responses: gateway_concurrency_limit: Concurrency limit exceeded
//	          for user, please retry later
//	provider: an upstream openai-responses relay profile ——
//	          单节点链在并发峰值下触发限流
//	重试阶梯: (1/20) 131 次、(2/20) 17 次、(3/20) 1 次 → 绝大多数第一次重试就成功
//
// 三个诊断结论（与 R170 的疑问逐条对应）：
//
//	1. 是哪个 provider？某上游 openai-responses 聚合网关，format=openai-responses。
//	   "openai-responses" 是**格式前缀**，不是配置名（日志里没有配置名）。
//	2. 可重试还是永久？**瞬时、可重试**，而且实测确实重试成功——正文明说
//	   "please retry later"。现有分类器把它当瞬时是对的：IsQuotaExhaustedMessage
//	   返回 false（不会误触发链轮换），isRetryableStreamError 返回 true。
//	3. F197 retryGuard 为什么没拦？**它不该拦，也不该被算作缺陷**。guard 统计的是
//	   「连续」失败，成功即 pass() 清零；这些错误后面紧跟着成功，所以 streak 永远
//	   到不了 20 —— 这是 guard 的正确行为（拦了反而会把一个活着的 provider 退役）。
//	   "(1/20)" 一直出现是因为每次都是**新的第一次重试并且成功**，不是计数被重置的 bug。
//
// 真正的缺陷只有一个：**退避节奏**。配置里 profile 3 的 retry_stream_interval_ms=750
// 是固定间隔，于是 15 个并发 worker 以 ~20 次/秒 反复撞一个刚刚说过"retry later"的
// 并发窗口 —— 这正是 R176 测到的吞吐下降（23.8 次/分 vs 41.3）。
// =============================================================================

// concurrencyErr 是生产那句错误的逐字复刻。
func concurrencyErr() error {
	return errors.New("openai-responses: gateway_concurrency_limit: Concurrency limit exceeded for user, please retry later")
}

// 红：修复前，并发限流沿用配置的固定 750ms —— 一个明确说 "retry later" 的
// 并发窗口被 15 个 worker 以 20 次/秒 反复撞击。
// 绿：并发限流必须走更大、带抖动的梯度，下界严格大于配置的 750ms。
//
// 断言方式刻意做成**纯函数**：F207/R178 复验指出，从日志正则抓退避值再靠
// `ctx.WithTimeout(150ms)` 取消来拿那一行，存在调度竞态（日志可能还没打出来，
// 或正则抓到配置值 750ms）→ 约 1/8 概率假红。纯函数没有 ctx、没有 sleep、
// 没有日志解析，因此在任何调度下都是同一个结果。
func TestF204ConcurrencyLimitBacksOffBeyondConfiguredInterval(t *testing.T) {
	configured := func(int) time.Duration { return 750 * time.Millisecond }

	// 抖动是随机的，所以断言的是**下界**（而非某个具体值）：至少 20 次采样，
	// 每一次都必须严格大于 750ms，且都落在合理上限内。
	for attempt := 0; attempt < 5; attempt++ {
		for i := 0; i < 20; i++ {
			d := taskLLMRetryBackoff(configured, attempt, concurrencyErr())
			if d <= 750*time.Millisecond {
				t.Fatalf("红/绿：attempt=%d 第 %d 次采样的退避=%v，必须严格大于配置的 750ms"+
					"（生产 145 次 20 次/秒的暴击）", attempt, i, d)
			}
			// 上界：base 封顶 30s，抖动最多 +50% → 45s。超出说明梯度算错了。
			if d > 45*time.Second {
				t.Fatalf("attempt=%d 退避=%v 超出设计上限（base 封顶 30s + ≤50%% 抖动）", attempt, d)
			}
		}
	}

	// 单调性：并发窗口需要越来越久的等待，attempt 越大下界越大。
	prev := time.Duration(0)
	for attempt := 0; attempt < 5; attempt++ {
		min := time.Duration(1 << 62)
		for i := 0; i < 200; i++ {
			if d := taskLLMRetryBackoff(configured, attempt, concurrencyErr()); d < min {
				min = d
			}
		}
		if min <= prev {
			t.Fatalf("attempt=%d 的最小退避 %v 未超过 attempt=%d 的 %v：梯度必须递增", attempt, min, attempt-1, prev)
		}
		prev = min
	}
}

// 绿（不破坏正常路径）：普通瞬时错误（非并发限流）必须**保持**配置的固定 750ms。
// 这是 operator 设定的节奏，不能被新逻辑悄悄改写。同样是纯函数断言。
func TestF204NormalTransientKeepsConfiguredInterval(t *testing.T) {
	configured := func(int) time.Duration { return 750 * time.Millisecond }
	transient := errors.New("dial tcp 127.0.0.1:8787: connection reset by peer")

	for attempt := 0; attempt < 5; attempt++ {
		if d := taskLLMRetryBackoff(configured, attempt, transient); d != 750*time.Millisecond {
			t.Fatalf("普通瞬时错误必须保持 operator 配置的 750ms，attempt=%d 实际 %v", attempt, d)
		}
	}
}

// 绿：并发限流仍然算「瞬时、可重试」，不得被升级成永久错误或额度耗尽——
// 后者会触发链轮换，把活着的 provider 换掉（R164 缺口④的同型错误）。
func TestF204ConcurrencyLimitStaysRetryableAndNoFailover(t *testing.T) {
	if llm.IsPermanentRequestError(concurrencyErr()) {
		t.Fatal("并发限流是瞬时事实，不得被判为永久请求错误")
	}
	if !isRetryableStreamError(concurrencyErr()) {
		t.Fatal("并发限流必须保持可重试（正文明说 retry later）")
	}
	if isQuotaExhaustedError(concurrencyErr()) {
		t.Fatal("并发限流恢复后自动消失，不得当作额度耗尽去轮换链")
	}
	if !llm.IsConcurrencyLimited(concurrencyErr()) {
		t.Fatal("必须能识别为并发限流信号（供退避使用）")
	}
}
