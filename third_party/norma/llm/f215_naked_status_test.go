package llm

import (
	"errors"
	"testing"
)

// =============================================================================
// F215 · R200 的两处裸状态子串（F211 漏网）
//
// 两处都是同一个缺陷：用 `strings.Contains(s, "status 400")` 这种前缀子串判断
// 「这条错误的状态码是 400」。它匹配的是**正文任意位置**出现的字样，而且不认数字
// 边界 —— `status 40001`（不少网关的 4 位业务错误码，正文里照抄 "status <code>"）
// 也含 `status 400`。
//
// 修复口径：状态码一律走 llm.HTTPStatus(err)（`status (\d{3})\b`，只读第一个
// 状态），文字措辞（invalid_request_error / rate_limit / requires adaptive
// thinking …）保持原样不动。测试锁的是「状态码判定」这一件事，措辞部分不许被顺手
// 改掉，所以下面同时保留了措辞类的护栏。
// =============================================================================

// 漏网 1（permanent.go:112）：4xx 永久判定。
//
// 红（修复前）：`status 40001` 含 `status 400` → IsPermanentRequestError=true，
// 一个非 4xx 的网关错误被当成「重发也不会有用」而立即放弃。
func TestF215Permanent4xxUsesRealStatusCode(t *testing.T) {
	// 红：4 位伪状态码不得被读成 4xx。
	for _, msg := range []string{
		`gw: status 40001: invalid params`,
		`gw: status 40101: auth subsystem unavailable`,
		`gw: status 40401: route table rebuilding`,
		`gw: status 42201: validation service down`,
	} {
		if IsPermanentRequestError(errors.New(msg)) {
			t.Errorf("4 位伪状态码不得被读成 4xx（修复前 status 40001 命中 \"status 400\" 被判永久）: %s", msg)
		}
	}
	// 绿：真正的 4xx 仍然永久（不许改过头）。
	for _, msg := range []string{
		"anthropic: status 400: unsupported_parameter: temperature",
		"anthropic: status 401: unauthorized",
		"anthropic: status 404: model not found",
		"openai: status 422: unprocessable entity",
	} {
		if !IsPermanentRequestError(errors.New(msg)) {
			t.Errorf("真正的 4xx 必须仍是永久: %s", msg)
		}
	}
}

// 漏网 1 的另一面：瞬时清单（permanent.go:61-67）里的 `status 429/408/5xx` 也是裸
// 子串，于是「自己的状态是 400，正文引用了上游的 429」被提前判成瞬时。
//
// 这类正文在 F211 之前就有先例（R164 缺口④ 正是一个 429 携带 is not allowed），
// 所以这不是假想的输入。
func TestF215PermanentNestedTransientStatusDoesNotWin(t *testing.T) {
	err := errors.New(`openai: status 400: unsupported_parameter: temperature ` +
		`(we earlier saw status 429 from the upstream pool)`)
	if !IsPermanentRequestError(err) {
		t.Error("自己的状态是 400 就必须按 400 判：正文里引用的上游 status 429 不得把 400 降级为瞬时")
	}
	// 反向护栏：自己的状态是 429，正文引用了上游 400，仍然必须可重试。
	err = errors.New(`openai: status 429: too many requests (upstream pool reported status 400 for another key)`)
	if IsPermanentRequestError(err) {
		t.Error("自己的状态是 429 就必须可重试：正文里引用的上游 status 400 不得把它提升为永久")
	}
}

// 漏网 2（permanent.go:168，IsThinkingModeRejected）：`status 42901: …thinking…`
// 被瞬时清单吞成 false，唯一一次「清空 thinking 再试一次」被静默放弃。
func TestF215ThinkingFallbackNotSwallowedBy4DigitStatus(t *testing.T) {
	// 红：4 位伪状态码不得冒充 429。
	err := errors.New(`openai: status 42901: model requires adaptive thinking`)
	if !IsThinkingModeRejected(err) {
		t.Error(`"status 42901" 不是 429，不得吞掉 thinking 回退（修复前 "status 429" 子串命中它）`)
	}
	// 绿：真正的 429/5xx/408 仍然不得触发回退（护栏，防止改反）。
	for _, msg := range []string{
		`openai: status 429: thinking is not allowed at this rate`,
		`anthropic: status 503: reasoning backend is not available`,
		`anthropic: status 408: thinking service is not available`,
	} {
		if IsThinkingModeRejected(errors.New(msg)) {
			t.Errorf("429/5xx/408 不得触发 thinking 回退（清空 thinking 修不好限流/过载）: %s", msg)
		}
	}
	// 绿：真正的 thinking 拒绝仍然触发回退。
	if !IsThinkingModeRejected(errors.New("openai: status 400: requires adaptive thinking")) {
		t.Error("真正的 thinking 模式拒绝必须触发回退")
	}
}