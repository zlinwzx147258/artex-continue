package server

import (
	"errors"
	"testing"
	"time"
)

// =============================================================================
// F211 / R193 · 任务层的两个 P0
//
// P0-2：server/task_llm.go 仍是裸 strings.Contains(s, "status 404") —— R171 修了
//       llm 层但从未回填这里，与 R171 在 llm 层消除的"正文任意位置"缺陷同源。
// P0-3：sameProviderRetryBackoff 的溢出（F204 的溢出修复只覆盖了三处退避中的一处）。
// =============================================================================

// P0-2 红/绿：4xx 的拒绝必须由**这条错误自己的状态码**决定。
//
// 修复前：`strings.Contains(s, "status 404")` 匹配正文任意位置。一个 429 的正文
// 里若引用了上游的 "status 404"，这里判"不重试"，而 llm 层（读第一个状态码 429）
// 判"瞬时、可重试" —— 正是 R171 在 llm 层消灭的那种分裂，只是位置换到了任务层。
func TestF211RetryLayerUsesOwnStatusNotNestedSubstring(t *testing.T) {
	// 红的样本：自身 429/500/408，正文里嵌了上游的 4xx 措辞。
	// 修复前这些全部被 strings.Contains 判成"不重试"。
	mustRetry := []string{
		`gw: status 429: upstream peer said status 404: model not found`,
		`gw: status 500: origin status 400: invalid_request_error`,
		`gw: status 408: peer status 422: unprocessable entity`,
		`gw: status 429: origin status 401: unauthorized`,
		`gw: status 503: upstream status 413: payload too large`,
	}
	for _, msg := range mustRetry {
		if !isRetryableStreamError(errors.New(msg)) {
			t.Errorf("自身的瞬时状态码必须可重试；嵌套的 4xx 正文不得翻转结论: %s", msg)
		}
	}

	// 绿的样本：自身就是 4xx，必须仍然不重试（护栏，防止改反）。
	mustNotRetry := []string{
		`openai: status 400: unsupported_parameter`,
		`anthropic: status 401: unauthorized`,
		`anthropic: status 404: model not found`,
		`openai: status 413: payload too large`,
		`openai: status 422: unprocessable entity`,
	}
	for _, msg := range mustNotRetry {
		if isRetryableStreamError(errors.New(msg)) {
			t.Errorf("自身的 4xx 确定性拒绝仍不得重试: %s", msg)
		}
	}
}

// P0-2 的 4 位状态码场景：与 llm/llmpool 口径一致，"status 40001" 不是 400。
// 修复前 status 400 的裸子串会命中 "status 40001" 的前缀，误判不重试。
func TestF211FourDigitStatusNotTreatedAs4xx(t *testing.T) {
	for _, msg := range []string{
		`gw: status 40001: weird but transient transport issue`,
		`gw: status 40401: weird but transient transport issue`,
	} {
		if !isRetryableStreamError(errors.New(msg)) {
			t.Errorf("4 位数字不是 4xx 状态码，应视为瞬时: %s", msg)
		}
	}
}

// P0-3：sameProviderRetryBackoff 的溢出。
//
// 修复前 attempt=35 → -351909h41m29s（负数），attempt=64 → 0s。
// min(d, 4s) 对负数不生效（负数 < 4s，原样返回）—— 这正是任务描述里指的
// "clamp 在负数时不成立"。修复必须在 << 之前夹 attempt，而不是依赖 min。
func TestF211SameProviderBackoffNeverNegativeOrZero(t *testing.T) {
	// 正常梯度：0.5s、1s、2s，然后封顶 4s。
	want := map[int]time.Duration{
		0: 500 * time.Millisecond,
		1: 1 * time.Second,
		2: 2 * time.Second,
		3: 4 * time.Second,
		4: 4 * time.Second,
	}
	for a, w := range want {
		if got := sameProviderRetryBackoff(a); got != w {
			t.Errorf("sameProviderRetryBackoff(%d) = %v, want %v（正常梯度不得变）", a, got, w)
		}
	}
	// 溢出区：修复前 35 是负数、64 是 0s。修复后一律 4s。
	for _, a := range []int{5, 20, 33, 34, 35, 40, 63, 64, 100, 1000} {
		d := sameProviderRetryBackoff(a)
		if d <= 0 {
			t.Errorf("sameProviderRetryBackoff(%d) = %v，必须是正数 —— 负/零会让 backoffSleep "+
				"立即返回，退避退化成密集重放（修复前 attempt=35 为负、64 为 0s）", a, d)
		}
		if d != 4*time.Second {
			t.Errorf("sameProviderRetryBackoff(%d) = %v，封顶后应为 4s", a, d)
		}
	}
}

// 三处退避梯度的溢出行为必须统一（P0-3 的"三处统一"要求）。
// concurrencyLimitBackoff 在 F204/R179 已经夹到 5；这里把三者放在一起断言，
// 防止将来只修其中一处又留下新的分裂。
func TestF211AllThreeBackoffLaddersAreOverflowSafe(t *testing.T) {
	type ladder struct {
		name string
		fn   func(int) time.Duration
	}
	ladders := []ladder{
		{"expBackoff(llm)", nil},             // 归 llm 包测（TestF211ExpBackoff...）
		{"concurrencyLimitBackoff", concurrencyLimitBackoff},
		{"sameProviderRetryBackoff", sameProviderRetryBackoff},
	}
	for _, l := range ladders {
		if l.fn == nil {
			continue // expBackoff 在 llm 包，跨模块不能直接调；由 llm 包的用例覆盖
		}
		for _, a := range []int{35, 64, 100} {
			// concurrencyLimitBackoff 带抖动，断言"是正且不超上限"。
			d := l.fn(a)
			if d <= 0 {
				t.Errorf("%s(%d) = %v，必须是正数", l.name, a, d)
			}
			if d > 45*time.Second {
				t.Errorf("%s(%d) = %v，超出设计上限 45s", l.name, a, d)
			}
		}
	}
}