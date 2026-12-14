package llmpool

import (
	"errors"
	"regexp"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// =============================================================================
// F211 / R193 · P0-1：status403Re 与 llmpool.statusRe 的口径分裂
//
// R193 实测：`status 40301:` 在 llm 层（`status (\d{3})\b`）不匹配，
// 在 llmpool（`status (\d{3})`）匹配 403。于是 isHardFailure 会对一个 llm 层
// 判定"不是 403"的 4 位数硬触发熔断。
//
// 修复：两处统一为 `status (\d{3})\b`。本文件用**跨包断言**锁住这一点 ——
// 只断言本包的 statusOf 不够，分裂的定义就是"两处不一致"。
// =============================================================================

// 两个正则必须逐字节相同。修复前本包的少一个 `\b`，这条断言红。
func TestF211StatusRegexIdenticalToLLM(t *testing.T) {
	const want = `status (\d{3})\b`
	if got := statusRe.String(); got != want {
		t.Errorf("llmpool.statusRe = %q, want %q（必须与 llm.status403Re 一致）", got, want)
	}
	// 独立再确认一次：用同一个正则在 llama 层能造出的字符串上，两包必须同值。
	// 这样即便将来把两处都改跑偏（例如同时去掉 \b），这里也会红。
	probe := regexp.MustCompile(want)
	for _, s := range []string{
		`status 40301: x`,
		`status 403: x`,
		`status 429: x`,
		`status 4030: x`,
	} {
		a := statusRe.FindStringSubmatch(s)
		b := probe.FindStringSubmatch(s)
		if (a == nil) != (b == nil) {
			t.Errorf("%q 上 llmpool 与期望正则结论不同: llmpool=%v probe=%v", s, a, b)
		}
	}
}

// 口径一致性的行为级断言：对同一批错误，llmpool.statusOf 与 llm.HTTPStatus
// 必须给出同一个状态码。修复前 "status 40301:" 上 statusOf=403、HTTPStatus=0。
func TestF211StatusCaliberMatchesLLM(t *testing.T) {
	cases := []string{
		// 分裂的实测样本（R193）
		`gw: status 40301: subscription required`,
		`gw: status 4030: nope`,
		`gw: status 40301: {"code":"SUBSCRIPTION_NOT_FOUND"}`,
		// 正常样本
		`openai-responses: status 403: SUBSCRIPTION_NOT_FOUND`,
		`anthropic: status 429: rate_limit_error`,
		`anthropic: status 400: invalid_request_error`,
		`gw: status 429: upstream peer said status 403: subscription required`,
		`dial tcp: connection reset by peer`,
	}
	for _, s := range cases {
		err := errors.New(s)
		got, want := statusOf(err), llm.HTTPStatus(err)
		if got != want {
			t.Errorf("口径分裂: %q -> llmpool.statusOf=%d, llm.HTTPStatus=%d（必须相等）", s, got, want)
		}
	}
}

// P0-1 的业务后果：一个 4 位"状态码"的错误不得触发硬熔断。
//
// 修复前：statusOf 读出 403 → isHardFailure 走 ClassifyForbidden 分支；而正文里
// 含 subscription → ForbiddenUnknown（因为 llm 层读不出 403）→ 返回 false。
// 但 statusOf 读出的 403 还会被 shouldFailover 当作 403 处理，两包对同一条错误的
// "它是不是 403" 给出了不同答案。修复后 statusOf=0（不是 403），结论唯一。
func TestF211FourDigitStatusIsNotA403ForTheBreaker(t *testing.T) {
	err := errors.New(`gw: status 40301: {"code":"SUBSCRIPTION_NOT_FOUND"}`)
	if code := statusOf(err); code != 0 {
		t.Fatalf("statusOf = %d，40301 不是 HTTP 状态码（修复前这里读出 403）", code)
	}
	// 没有状态码 ⇒ 传输层类失败，可故障转移；绝不是"确定性 403 永久失败"。
	if !shouldFailover(t.Context(), err) {
		t.Error("4 位数字的错误应按「无状态码」处理，不得被当成确定性 403 而拒绝故障转移")
	}
}
