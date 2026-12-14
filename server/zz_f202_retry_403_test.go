package server

import (
	"errors"
	"testing"
)

// =============================================================================
// F202 · 403 语义分裂的重试层
//
// `permanent.go`(F201) 已把 403 移出永久清单，但本文件的 isRetryableStreamError
// 仍把 403 整体列为「不重试」，于是「移出永久」在重试层没有生效 —— 同一个 403，
// 分类器说"可重试"，重试层说"不重试"。
//
// 修复后两层共用 norma/llm 的同一个 403 分类器：措辞说永久才不重试，措辞说临时
// （封禁/WAF/限流）就重试，裸 403 沿用 F201 的保守姿态（可重试）。
// =============================================================================

// 临时封禁 / WAF / 限流的 403 必须可重试。修复前这些全部返回 false（红）。
func TestF202RetryLayerRetriesTransient403(t *testing.T) {
	for _, msg := range []string{
		"anthropic: status 403: temporarily banned due to repeated violations",
		"openai: status 403: request blocked by WAF, please try again later",
		"status 403: rate limit exceeded for this key",
		"status 403: too many requests from your IP",
	} {
		if !isRetryableStreamError(errors.New(msg)) {
			t.Errorf("临时性 403 必须允许同 provider 重试: %s", msg)
		}
	}
}

// 鉴权/订阅失败是「人修才会变」的 403，重试只是白烧预算，仍不重试。
// 这是 F201 想避免的镜像代价：整族放开会把 8 次重试全烧在一个死账号上。
func TestF202RetryLayerRefusesPermanent403(t *testing.T) {
	for _, msg := range []string{
		`openai: status 403: {"error":{"code":"API_REQUEST_ERROR_CODE","message":"Error 403: client-supplied \"providerOptions\" model routing is not supported"}}`,
		`openai-responses: status 403: {"error":{"type":"permission_error","message":"An active OpenCode Go subscription is required to use OpenCode Go models."}}`,
		`openai-responses: status 403: {"code":"SUBSCRIPTION_NOT_FOUND","message":"No active subscription found for this group"}`,
		`anthropic: status 403: {"type":"error","error":{"type":"permission_error","message":"invalid api key"}}`,
	} {
		if isRetryableStreamError(errors.New(msg)) {
			t.Errorf("永久性 403 不得重试: %s", msg)
		}
	}
}

// 回归护栏：F202 只改 403，其余确定性 4xx 与上下文过长、额度耗尽的结论不得变。
func TestF202RetryLayerKeepsOtherRefusals(t *testing.T) {
	for _, msg := range []string{
		"openai: status 400: unsupported_parameter",
		"anthropic: status 401: unauthorized",
		"anthropic: status 404: model not found",
		"openai: status 422: unprocessable entity",
		"openai: status 413: payload too large",
		"anthropic: context length exceeded",
		"openai: billing_hard_limit_reached",
	} {
		if isRetryableStreamError(errors.New(msg)) {
			t.Errorf("确定性拒绝/额度耗尽仍不得重试: %s", msg)
		}
	}
	// 瞬时错误必须继续可重试（防止护栏写反）。
	for _, msg := range []string{
		"status 408: request timeout",
		"status 429: rate limit exceeded",
		"status 503: service unavailable",
		"dial tcp: connection reset by peer",
	} {
		if !isRetryableStreamError(errors.New(msg)) {
			t.Errorf("瞬时错误应可重试: %s", msg)
		}
	}
}