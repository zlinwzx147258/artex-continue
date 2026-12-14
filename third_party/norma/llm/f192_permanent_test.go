package llm

import (
	"errors"
	"testing"
)

// F192 · 红/绿基线。
//
// 生产实测（startup-b13.log）：compaction 36 分钟内 321 次 status 400，全部是同一句
// "model \"MiniMax-M3.1-Flash\" requires adaptive thinking; thinking.type=\"disabled\"
// ... is not allowed (2013)"，同批 block 反复重发。
//
// 修复前的分类器不存在：所有非 overflow 错误都被上层当作「瞬时」重试。这些测试锁定
// 修复后必须成立的分类语义 —— 修复前 isPermanentRequestError 未实现，此文件无法编译
// （编译失败本身即是红）。

// 生产日志里那一行错误的逐字复现（去掉 request_id）。
const productionMiniMax400 = `anthropic: status 400: {"type":"error","error":{"type":"invalid_request_error","message":"invalid params, model \"MiniMax-M3.1-Flash\" requires adaptive thinking; thinking.type=\"disabled\" (including reasoning.effort=none) is not allowed (2013)"},"request_id":"074cffd66ebd8a536ae3dca364ae09d2"}`

func TestF192MiniMaxThinkingDisabledIsPermanent(t *testing.T) {
	err := errors.New(productionMiniMax400)
	if !IsPermanentRequestError(err) {
		t.Fatal("生产里那句 400 必须判为永久错误（不可重试）；否则 compaction 会一直重发同一请求")
	}
	if !IsThinkingModeRejected(err) {
		t.Fatal("这句 400 的特异性在于 thinking 被拒，必须能被识别出来走 (b) 的「不再断言」回退")
	}
}

func TestF192Other400sArePermanent(t *testing.T) {
	for _, msg := range []string{
		"openai: status 400: unsupported_parameter: 'max_tokens'",
		"anthropic: status 400: {\"type\":\"invalid_request_error\"}",
		"anthropic: status 401: unauthorized",
		// F201/R164 缺口④: `status 403: forbidden` 已从本清单移除。403 不是「这个
		// 请求永远会被拒」，而是提供方侧状态：可能是临时封禁（temporarily banned），
		// 可能是网关/WAF 拦截。把它判永久会让一次封禁 poison 该 block 6 小时，而正确
		// 动作是退避后重试。见 TestF201ForbiddenIsNotPermanent。
		"anthropic: status 404: model not found",
		"openai: status 422: unprocessable entity",
	} {
		if !IsPermanentRequestError(errors.New(msg)) {
			t.Fatalf("应当永久不可重试: %s", msg)
		}
	}
}

// 400 里有一类是可以靠「缩小请求」修好的，绝不能归为永久 —— 否则会把本可自愈的
// 大图请求直接放弃。这类必须先被排除。
func TestF192ShrinkableRejectionsAreNotPermanent(t *testing.T) {
	for _, msg := range []string{
		"anthropic: status 400: image exceeds 5 MB maximum",              // 图过大 → imagebudget 会缩
		"anthropic: status 413: request body too large",                  // 载荷过大
		"openai: status 400: payload_too_large",                          //
		"anthropic: status 400: prompt is too long",                      // overflow 家族
		"openai: status 400: context_length_exceeded",                    //
		"anthropic: status 400: max_tokens: 200000 > model maximum 8192", // 调用方可调小
	} {
		if IsPermanentRequestError(errors.New(msg)) {
			t.Fatalf("可通过缩小/调整请求修复的错误不得判为永久: %s", msg)
		}
	}
}

// 瞬时错误必须仍然可重试：修复不能把 429/5xx 也一棍子打死。
func TestF192TransientStaysRetryable(t *testing.T) {
	for _, msg := range []string{
		"anthropic: status 429: rate_limit_error",
		"anthropic: status 503: overloaded_error",
		"anthropic: status 500: internal",
		"connection reset by peer",
	} {
		if IsPermanentRequestError(errors.New(msg)) {
			t.Fatalf("瞬时错误被误判为永久，会丢掉本该成功的重试: %s", msg)
		}
	}
	if IsThinkingModeRejected(errors.New("anthropic: status 429: rate_limit_error")) {
		t.Fatal("429 不是 thinking 被拒，不得触发 (b) 回退（那会多打一次 API）")
	}
}

// 一个普通 400（与 thinking 无关）必须永久，但不得触发 thinking 回退。
func TestF192Plain400PermanentButNoThinkingFallback(t *testing.T) {
	err := errors.New("openai: status 400: unsupported_parameter: temperature")
	if !IsPermanentRequestError(err) {
		t.Fatal("普通 400 必须永久")
	}
	if IsThinkingModeRejected(err) {
		t.Fatal("与 thinking 无关的 400 不得触发 thinking 回退")
	}
}