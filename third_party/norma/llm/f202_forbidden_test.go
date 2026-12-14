package llm

import (
	"errors"
	"testing"
)

// =============================================================================
// F202 · 403 语义分裂（R169 记录、F201 遗留）
//
// F201 把 403 整族移出永久清单，理由是「403 可能是临时封禁/网关拦截」。这个理由
// 对**临时封禁**成立，对**鉴权/订阅失败**不成立，而后者是生产实测到的全部 403：
//
//	配置 "11"(cline-pass): 403 client-supplied "providerOptions" model routing is not supported
//	配置 "opencode":       403 permission_error: An active OpenCode Go subscription is required
//	compaction/planner:    403 SUBSCRIPTION_NOT_FOUND / SUBSCRIPTION_INVALID(expired)
//
// 整族放开的代价是可测的：startup-restore.log 里 66 个 block-group 各重发同一个
// 403 共 8 次，间隔 10 分钟一处，全程没有一次会成功。而 task_llm 的重试层仍把
// 403 列为「不重试」，两处对同一个状态给出相反结论。
//
// 修法：403 按**正文语义**分三类，不再整族定性。
//   - 临时措辞（temporarily banned / WAF / 限流 / 稍后重试）→ 可重试，不判永久
//   - 永久措辞（subscription / permission / credential / not supported…）→ 判永久
//   - 无措辞（裸 403: forbidden）→ 沿用 F201 的保守姿态，不判永久（不 poison 6h）
// =============================================================================

// 生产实测的四条 403 文案，全部是「人修才会变」。修复前它们判 permanent=false，
// 于是 compaction 每轮重发、task_llm 又拒绝重试 —— 两头都不对。
func TestF202Production403BodiesArePermanent(t *testing.T) {
	for _, msg := range []string{
		`openai: status 403: {"error":{"code":"API_REQUEST_ERROR_CODE","message":"Error 403: client-supplied \"providerOptions\" model routing is not supported"}}`,
		`openai-responses: status 403: {"error":{"type":"permission_error","message":"An active OpenCode Go subscription is required to use OpenCode Go models."}}`,
		`openai-responses: status 403: {"code":"SUBSCRIPTION_NOT_FOUND","message":"No active subscription found for this group"}`,
		`openai-responses: status 403: {"code":"SUBSCRIPTION_INVALID","message":"error: code=403 reason=\"SUBSCRIPTION_EXPIRED\" message=\"subscription has expired\" metadata=map[]"}`,
		// 鉴权类：生产没撞到，但是 403 最经典的语义，必须一并覆盖，
		// 否则「鉴权 403 浪费重试」这条顾虑没有被真正解决。
		`anthropic: status 403: {"type":"error","error":{"type":"permission_error","message":"invalid api key"}}`,
		`openai: status 403: Access denied: insufficient permissions for this resource`,
		`anthropic: status 403: {"error":{"message":"unauthorized: credential revoked"}}`,
	} {
		if !IsPermanentRequestError(errors.New(msg)) {
			t.Errorf("403 携带「人修才会变」的措辞时必须判永久（否则无限重发同一个死请求）: %s", msg)
		}
	}
}

// F201 的原始理由必须继续成立：真正的临时封禁/网关拦截不判永久。
func TestF202Transient403StaysRetryable(t *testing.T) {
	for _, msg := range []string{
		"anthropic: status 403: temporarily banned due to repeated violations",
		"anthropic: status 403: access temporarily banned",
		"openai: status 403: request blocked by WAF, please try again later",
		"status 403: too many requests from your IP",
		"status 403: rate limit exceeded for this key",
	} {
		if IsPermanentRequestError(errors.New(msg)) {
			t.Errorf("临时封禁/网关拦截的 403 不得判永久（会 poison 6 小时）: %s", msg)
		}
		if Kind := ClassifyForbidden(errors.New(msg)); Kind != ForbiddenTransient {
			t.Errorf("应归为 ForbiddenTransient，得到 %v: %s", Kind, msg)
		}
	}
}

// 裸 403 没有语义证据，沿用 F201 的保守姿态：不判永久。
// 这条同时是 F201 断言的回归护栏（TestF201ForbiddenIsNotPermanent 仍须为绿）。
func TestF202Bare403StaysNonPermanent(t *testing.T) {
	for _, msg := range []string{
		"anthropic: status 403: forbidden",
		"openai: status 403: ",
	} {
		if IsPermanentRequestError(errors.New(msg)) {
			t.Errorf("无措辞的裸 403 不得判永久: %s", msg)
		}
		if Kind := ClassifyForbidden(errors.New(msg)); Kind != ForbiddenUnknown {
			t.Errorf("裸 403 应归为 ForbiddenUnknown，得到 %v: %s", Kind, msg)
		}
	}
}

// 非 403 的错误一律不得被 403 分类器染指 —— 尤其 429 + "is not allowed"
// （R164 缺口④的原始 bug）必须仍是可重试。
func TestF202ClassifierIgnoresNon403(t *testing.T) {
	for _, msg := range []string{
		`anthropic: status 429: {"type":"error","error":{"type":"rate_limit_error","message":"requests is not allowed at this time"}}`,
		`openai: status 401: unauthorized`,
		`openai: status 400: permission_error in request body`,
		`status 500: subscription backend permission denied`,
	} {
		if Kind := ClassifyForbidden(errors.New(msg)); Kind != ForbiddenUnknown {
			t.Errorf("非 403 不得被 403 分类器命中，得到 %v: %s", Kind, msg)
		}
	}
	if ClassifyForbidden(nil) != ForbiddenUnknown {
		t.Error("nil 必须归为 ForbiddenUnknown")
	}
}