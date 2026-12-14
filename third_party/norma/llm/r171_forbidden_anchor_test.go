package llm

import (
	"errors"
	"testing"
)

// R171 · 独立于 F202 的测试（审查员自写，不复用 F202 用例）。
//
// forbidden.go 的注释写了一条不变量：
//
//	Only "status 403" is treated as a 403 … so matching a bare "403" would let a
//	429 whose body echoes the number be reclassified (R164 缺口④ was exactly a
//	429 being mistreated; it must not come back through this door).
//
// 但实现用的是 strings.Contains(s, "status 403")，它匹配的是「正文里任何位置出现
// status 403」，而不是「这条错误的 HTTP 状态是 403」。于是一个 **429/500** 的正文里
// 若嵌入了上游的 "status 403: subscription required"，就会被判 ForbiddenPermanent，
// 重试层据此不再重试 —— R164 缺口④（429 被当永久、白烧重试预算）从这扇门回来了。
//
// llmpool.statusOf 用的是 `status (\d{3})` 取**第一个**状态码，两处对「这条错误是
// 不是 403」的判定因此不一致。修法：ClassifyForbidden 只看第一个状态码，并要求它
// 恰好是 403（`\b` 同时排除 "status 40301" 这种 4 位数字）。
func TestR171NestedStatus403InOtherStatusIsNotThisErrors403(t *testing.T) {
	cases := []string{
		// 真实的 429/500/408：正文里嵌了上游的 403 措辞。
		`gw: status 429: upstream peer said status 403: subscription required`,
		`gw: status 500: origin status 403: permission denied`,
		`gw: status 408: peer status 403: access denied`,
		`gw: status 429: origin status 403: credential revoked`,
	}
	for _, s := range cases {
		if got := ClassifyForbidden(errors.New(s)); got != ForbiddenUnknown {
			t.Errorf("nested 403 inside a non-403 status must not be classified as this error's 403: %q -> %s", s, got)
		}
	}
}

// 对照组：真正的 403 仍按正文三分类，一个都不能退化。这不是复述 F202 —— 这里刻意
// 用生产日志里抓到的 4 种原始正文（startup-restore.log / startup-b13.log）。
func TestR171Real403BodiesStillClassified(t *testing.T) {
	perm := []string{
		`openai-responses: status 403: {"code":"SUBSCRIPTION_INVALID","message":"error: code=403 reason=\"SUBSCRIPTION_EXPIRED\" message=\"subscription has expired\" metadata=map[]"}`,
		`openai-responses: status 403: {"code":"SUBSCRIPTION_NOT_FOUND","message":"No active subscription found for this group"}`,
		`openai-responses: status 403: {"error":{"code":"API_REQUEST_ERROR_CODE","message":"Error 403: client-supplied \"providerOptions\" model routing is not supported"}}`,
		`openai-responses: status 403: {"error":{"type":"permission_error","message":"An active OpenCode Go subscription is required to use OpenCode Go models."}}`,
	}
	for _, s := range perm {
		if got := ClassifyForbidden(errors.New(s)); got != ForbiddenPermanent {
			t.Errorf("production 403 body must stay permanent: %q -> %s", s, got)
		}
	}
	if got := ClassifyForbidden(errors.New("openai: status 403: forbidden")); got != ForbiddenUnknown {
		t.Errorf("bare 403 must stay non-permanent (F201 conservative stance): %s", got)
	}
	if got := ClassifyForbidden(errors.New("x: status 403: temporarily banned")); got != ForbiddenTransient {
		t.Errorf("temporarily banned must stay transient: %s", got)
	}
}

// 4 位数字不是 HTTP 状态码，不能被当成 403（`\d{3}\b` 的另一半）。
func TestR171FourDigitStatusIsNot403(t *testing.T) {
	if got := ClassifyForbidden(errors.New(`x: status 40301: subscription required`)); got != ForbiddenUnknown {
		t.Errorf("40301 is not the 403 status: %s", got)
	}
}