package llm

import (
	"errors"
	"testing"
	"time"
)

// =============================================================================
// F211 / R193 · 三个 P0 的技术债回归
//
// 这份测试是对着「修复前的实际行为」写的，不是对着注释写的。每个用例都注明了
// 修复前会得到什么结果（红）以及为什么。
// =============================================================================

// P0-1（llm 侧的一半）：4 位「状态码」不是 403。
//
// 修复前 llmpool.statusRe 是 `status (\d{3})`，没有 `\b`，于是 "status 40301:"
// 在 llmpool 里读出 403、在 llm 层读出「没有状态」—— 同一个错误两种结论。
// 跨包的一致性断言在 llmpool 包（TestF211StatusCaliberMatchesLLM）；这里锁 llm
// 这一侧的语义。
func TestF211HTTPStatusAnchoredAtDigitBoundary(t *testing.T) {
	cases := []struct {
		text string
		want int
	}{
		// 4 位数字不是 HTTP 状态码：`\d{3}\b` 不匹配，旧正则 `\d{3}` 会读出 403。
		{`gw: status 40301: subscription required`, 0},
		{`gw: status 4030: nope`, 0},
		// 真正的形式仍然要读出来。
		{`openai-responses: status 403: SUBSCRIPTION_NOT_FOUND`, 403},
		{`anthropic: status 429: rate_limit_error`, 429},
		{`anthropic: status 400: invalid_request_error`, 400},
		// 取**第一个**状态码，不是正文里嵌套的上游状态。
		{`gw: status 429: upstream peer said status 403: subscription required`, 429},
		{`gw: status 500: origin status 403: permission denied`, 500},
		// 没有状态。
		{`dial tcp: connection reset by peer`, 0},
	}
	for _, c := range cases {
		if got := HTTPStatus(errors.New(c.text)); got != c.want {
			t.Errorf("HTTPStatus(%q) = %d, want %d", c.text, got, c.want)
		}
	}
	if got := HTTPStatus(nil); got != 0 {
		t.Errorf("HTTPStatus(nil) = %d, want 0", got)
	}
}

// P0-1 的语义后果：一个「4 位状态码」的错误，llm 层不得把它当 403 分类。
// 修复前 llmpool.isHardFailure 会对它熔断（那边读出 403 + 正文含 subscription），
// 而本层判 ForbiddenUnknown。
func TestF211FourDigitStatusIsNotClassifiedAs403(t *testing.T) {
	err := errors.New(`gw: status 40301: {"code":"SUBSCRIPTION_NOT_FOUND"}`)
	if got := ClassifyForbidden(err); got != ForbiddenUnknown {
		t.Errorf("40301 不是 403，不得分类为 %s", got)
	}
}

// 附加 P0（R193 的第三处）：permanent.go:152 的 403 分裂。
//
// **位置更正（我一开始改错了函数）**：`"status 403"` 那条裸子串在
// **`IsThinkingModeRejected`** 的瞬时常量里（原 permanent.go:152），不在
// `isPermanentRequestError` 里。所以这个缺陷的实际后果不是"永久/瞬时判反"，
// 而是**吞掉了 thinking 回退**：
//
//	一个真正的 thinking 模式拒绝（正文含 "requires adaptive thinking" /
//	"is not allowed"），只要正文任何位置出现过 "status 403" 字样（例如上游把
//	403 的措辞嵌进了这句 400/200 的错误里），`IsThinkingModeRejected` 就返回
//	false —— 唯一一次"清空 thinking 再试一次"的机会被静默放弃，请求进入
//	6 小时不重试（F201 缺口③ 修复的正是这件事）。
//
// 修复后：403 由"这条错误自己的状态码"决定（isForbiddenStatus），正文里嵌套的
// 403 字样不再冒充证据。
func TestF211ThinkingFallbackNotLostToNested403Substring(t *testing.T) {
	// 自己的状态是 400，是真正的 thinking 模式拒绝，但正文里嵌了上游 403 措辞。
	// 修复前 "status 403" 子串命中 transient 清单 → 返回 false（丢掉回退）。
	err := errors.New(`openai: status 400: invalid_request_error: requires adaptive thinking; ` +
		`(upstream earlier said status 403: subscription required for another route)`)
	if !IsThinkingModeRejected(err) {
		t.Error("P0（附加）：这是真正的 thinking 模式拒绝，必须触发「清空 thinking 再试一次」；" +
			`修复前永久清单里的裸子串 "status 403" 会命中它，把回退静默吞掉`)
	}
	// 真正的 403 仍然不得触发 thinking 回退（护栏，防止改反）。
	for _, msg := range []string{
		`openai-responses: status 403: {"code":"SUBSCRIPTION_NOT_FOUND","message":"No active subscription found"}`,
		`anthropic: status 403: thinking is not supported for this endpoint`,
		`anthropic: status 403: forbidden`,
	} {
		if IsThinkingModeRejected(errors.New(msg)) {
			t.Errorf("403 不得触发 thinking 回退（清空 thinking 修不好订阅/权限）: %s", msg)
		}
	}
	// 4 位"状态码"不是 403：与总口径一致。
	if !IsThinkingModeRejected(errors.New(`openai: status 40001: requires adaptive thinking`)) {
		t.Error(`"status 40001" 不是 403，不得被当成 403 而吞掉 thinking 回退`)
	}
}

// 403 在两层之间必须给出一致结论（P0 附加要消除的分裂本身）。
//
// 对同一批 403 错误：ClassifyForbidden 的判定 与 IsThinkingModeRejected 的
// "是否值得再试一次" 不得互相矛盾 —— 任何 403 都不该触发 thinking 回退，
// 而带永久措辞的 403 必须被 isPermanentRequestError 判永久。
func TestF211ForbiddenVerdictsAgreeAcrossLayers(t *testing.T) {
	bodies := []string{
		`openai-responses: status 403: {"code":"SUBSCRIPTION_NOT_FOUND","message":"No active subscription found for this group"}`,
		`anthropic: status 403: {"type":"error","error":{"type":"permission_error","message":"invalid api key"}}`,
		`anthropic: status 403: temporarily banned due to repeated violations`,
		`anthropic: status 403: forbidden`,
		`openai: status 403: request blocked by WAF, please try again later`,
	}
	for _, body := range bodies {
		err := errors.New(body)
		kind := ClassifyForbidden(err)
		perm := IsPermanentRequestError(err)
		fallback := IsThinkingModeRejected(err)

		if fallback {
			t.Errorf("任何 403 都不得触发 thinking 回退（清空 thinking 修不好 403）: %s", body)
		}
		if (kind == ForbiddenPermanent) != perm {
			t.Errorf("分裂: ClassifyForbidden=%s 但 IsPermanentRequestError=%v: %s", kind, perm, body)
		}
	}
}

// 移除裸子串后，"status 403" 不得再作为**正文任意位置**的证据影响判定：
// 一个 400 的正文里嵌了上游 "status 403: subscription required" 时，结论必须由
// 它自己的 400 决定，而不是被那句 403 的状态子串翻成"可重试"。
//
// 注意范围：这里刻意用**永久措辞**的嵌套 403（subscription）。"temporarily banned"
// 这类**正文措辞**条目是有意保留的、与状态无关的（F201），它命中任何状态的正文都
// 算数 —— 本测试不推翻那条设计，只锁"状态子串不得冒充证据"。
func TestF211Nested403SubstringDoesNotFlipNon403Verdict(t *testing.T) {
	// 自己的状态是 400（永久），正文嵌了上游的 403 状态子串。
	// 旧 transient 清单里有 "status 403" → 会判 false（可重试），把永久错误放开。
	err := errors.New(`anthropic: status 400: invalid_request_error; upstream said status 403: subscription required`)
	if isForbiddenStatus(err) {
		t.Fatal("前提不成立：这条错误的自身状态是 400，不是 403")
	}
	if !IsPermanentRequestError(err) {
		t.Error(`自己的 400 必须按 400 判永久；正文里嵌套的 "status 403" 状态子串不得把它翻成可重试`)
	}
}

// P0-3：expBackoff 的溢出。
//
// 修复前 attempt=35 → 负数（500ms<<35 溢出 int64），attempt=64 → 0s。
// 而 `if d > 8s` 对负数不成立，负数原样返回；backoffSleep 见 d<=0 立即返回 →
// 退避退化成密集重放（正是 F204 要消灭的"20 次/秒"）。
func TestF211ExpBackoffNeverNegativeOrZero(t *testing.T) {
	// 正常梯度不得改变：0.5s、1s、2s、4s、8s，然后封顶。
	want := map[int]time.Duration{
		0: 500 * time.Millisecond,
		1: 1 * time.Second,
		2: 2 * time.Second,
		3: 4 * time.Second,
		4: 8 * time.Second,
		5: 8 * time.Second,
	}
	for a, w := range want {
		if got := expBackoff(a); got != w {
			t.Errorf("expBackoff(%d) = %v, want %v（正常梯度不得变）", a, got, w)
		}
	}
	// 溢出区：修复前 35 → -351909h41m29s，64 → 0s。修复后一律 8s。
	for _, a := range []int{6, 20, 33, 34, 35, 40, 63, 64, 100, 1000} {
		d := expBackoff(a)
		if d <= 0 {
			t.Errorf("expBackoff(%d) = %v，必须是正数 —— 负/零退避会让 backoffSleep 立即返回，"+
				"重试退化成密集重放（修复前 attempt=35 是负数、64 是 0s）", a, d)
		}
		if d > 8*time.Second {
			t.Errorf("expBackoff(%d) = %v，超出 8s 封顶", a, d)
		}
		if d != 8*time.Second {
			t.Errorf("expBackoff(%d) = %v，封顶后应为 8s", a, d)
		}
	}
}
