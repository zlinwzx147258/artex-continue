package llm

import (
	"errors"
	"fmt"
	"strings"
	"testing"
)

// =============================================================================
// F214 / R198 缺口 3 · ClassifyForbiddenDetail 必须与 ClassifyForbidden 逐值相同
//
// 新增 ClassifyForbiddenDetail 只用于日志，但它一旦与 ClassifyForbidden 分叉，
// 日志就会开始「说谎」—— 说 permanent 而实际判 transient，比没有日志更糟。
// 这个测试用穷举把它钉住：
//   - 词表里每一个条目，包成 403 正文，两函数结论必须一致；
//   - 裸 403 / 非 403 / 嵌套状态码等边界样本同样一致。
// =============================================================================

func TestF214DetailAgreesWithClassifyForbidden(t *testing.T) {
	msgs := []string{
		// 裸 403 与边界
		`openai: status 403: forbidden`,
		`openai: status 403:`,
		`openai: status 40301: not a 403`,
		``,
		// 非 403
		`openai: status 429: rate_limit_error`,
		`openai: status 500: internal`,
		// 正文引用上游 403，但自身不是 403（F202/R171 的口径）
		`gw: status 429: upstream said status 403: subscription required`,
		`gw: status 400: peer status 403: permission denied`,
	}
	// 词表条目逐条包成 403 正文。
	for _, w := range forbiddenTransient {
		msgs = append(msgs, fmt.Sprintf(`openai: status 403: {"error":{"message":%q}}`, w))
	}
	for _, w := range forbiddenPermanent {
		msgs = append(msgs, fmt.Sprintf(`openai: status 403: {"error":{"message":%q}}`, w))
	}

	for _, msg := range msgs {
		var err error
		if msg != "" {
			err = errors.New(msg)
		}
		want := ClassifyForbidden(err)
		got := ClassifyForbiddenDetail(err)
		if got.Kind != want {
			t.Errorf("分叉：msg=%q ClassifyForbidden=%v Detail.Kind=%v", msg, want, got.Kind)
		}
		// 非 403 不得被 Detail 报告成 403。
		if want == ForbiddenUnknown && got.Status == 403 && HTTPStatus(err) != 403 {
			t.Errorf("状态码口径分叉：msg=%q", msg)
		}
	}
}

// 命中词必须真的出现在正文里，否则日志里给出的「依据」是错的。
func TestF214DetailMatchedKeywordActuallyOccurs(t *testing.T) {
	cases := []string{
		`openai: status 403: {"error":{"message":"Error 403: client-supplied model routing is not supported"}}`,
		`openai: status 403: {"code":"SUBSCRIPTION_NOT_FOUND","message":"No active subscription found"}`,
		`gw: status 403: {"message":"temporarily banned, please try again later"}`,
		`gw: status 403: {"message":"cloudflare captcha required"}`,
	}
	for _, msg := range cases {
		d := ClassifyForbiddenDetail(errors.New(msg))
		if d.Kind == ForbiddenUnknown {
			t.Errorf("msg=%q 应被分类，实际 unknown", msg)
			continue
		}
		if d.Matched == "" {
			t.Errorf("msg=%q 分类为 %v 但没有记录命中词", msg, d.Kind)
			continue
		}
		if !containsFold(msg, d.Matched) {
			t.Errorf("命中的词 %q 并不在正文里：%s", d.Matched, msg)
		}
	}
}

// 裸 403 必须报 unknown、无命中词 —— 这正是「保守不判永久」的那条路径。
func TestF214BareForbiddenIsConservative(t *testing.T) {
	d := ClassifyForbiddenDetail(errors.New(`openai: status 403: {"message":"forbidden"}`))
	if d.Kind != ForbiddenUnknown {
		t.Fatalf("裸 403 应判 unknown（保守），实际 %v", d.Kind)
	}
	if d.Matched != "" {
		t.Fatalf("裸 403 不应有命中词，实际 %q", d.Matched)
	}
	if d.Status != 403 {
		t.Fatalf("Status 应为 403，实际 %d", d.Status)
	}
}

// 非 403 的 Detail 必须完全没有证据可言（Status 非 403、无命中词、unknown）。
func TestF214NonForbiddenHasNoEvidence(t *testing.T) {
	d := ClassifyForbiddenDetail(errors.New(`anthropic: status 429: rate_limit_error, subscription maybe`))
	if d.Status == 403 || d.Kind != ForbiddenUnknown || d.Matched != "" {
		t.Fatalf("非 403 不得进入三分类：%+v", d)
	}
}

func containsFold(s, sub string) bool {
	if sub == "" {
		return false
	}
	lowers, lowersub := strings.ToLower(s), strings.ToLower(sub)
	if len(lowersub) > len(lowers) {
		return false
	}
	for i := 0; i+len(lowersub) <= len(lowers); i++ {
		if lowers[i:i+len(lowersub)] == lowersub {
			return true
		}
	}
	return false
}