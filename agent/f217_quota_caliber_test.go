package agent

import "testing"

// =============================================================================
// F217 / R209 · 判定点 C 与 D 的语义锁
//
// C（nonFailoverHTTPStatus）和 D（"status 402"）在 agent 层，F211 从未触碰。
// 它们和 norma/llm 的 `status (\d{3})\b` **不是同一个问题**：
//
//	A/B 问「这条错误自己的状态码是几」→ 必须窄、与 llm 完全同口径。
//	C/D 问「这段正文有没有提到一个不该故障转移的额度类别」→ 必须宽，
//	    因为要拦的是上游任意写法，包括 SDK 自己不会生成的 `status=503`。
//
// 所以这里的修法是：C 自带 (?i)（不再把大小写不敏感寄托在调用方身上），
// D 从裸子串 "status 402" 改成共享的 HTTPStatus==402（补上缺失的 \b 锚）。
// 下面既锁住「宽得对」，也锁住「别被误统一成窄口径」。
// =============================================================================

// C：额度否决必须继续覆盖各种非 SDK 写法 —— 统一成 HTTPStatus 就会漏判。
func TestF217QuotaVetoStaysWide(t *testing.T) {
	cases := []string{
		`status=503: insufficient_quota`,       // 等号，SDK 不生成
		`HTTP 403: billing_hard_limit_reached`, // 无 "status" 二字
		`HTTP status 401: insufficient_quota`,  // http status
		`status code 500: quota exceeded`,      // status code
		`STATUS CODE 503: insufficient_quota`,  // 大写
		`HTTP 502: billing hard limit`,         // 大写 HTTP
	}
	for _, msg := range cases {
		if IsQuotaExhaustedMessage(msg) {
			t.Errorf("%q: 被判成额度耗尽，否决规则(C)漏了这条写法", msg)
		}
	}
}

// C 的大小写不敏感必须由正则自己承担：函数体外（或未来新增调用方）不保证先
// ToLower。这里直接对正则断言，绕开函数的 ToLower。
func TestF217NonFailoverRegexIsCaseInsensitiveOnItsOwn(t *testing.T) {
	for _, msg := range []string{
		`STATUS 403: x`,
		`Status Code 401: x`,
		`HTTP STATUS 500: x`,
	} {
		if !nonFailoverHTTPStatus.MatchString(msg) {
			t.Errorf("%q: 正则自身不具备大小写不敏感（(?i) 丢了）", msg)
		}
	}
}

// D：402 走共享口径，修好裸子串缺的 \b —— 四位数不再被读成 402。
//
// "status 40201" 修复前匹配子串 "status 402" → 判额度耗尽；
// 修复后 HTTPStatus 要求后接字边界 → 不是 402。
func TestF217BareStatus402NeedsWordBoundary(t *testing.T) {
	if !IsQuotaExhaustedMessage(`openai: status 402: no credit`) {
		t.Error("`status 402` 必须仍然判额度耗尽（D 的正面用例）")
	}
	if IsQuotaExhaustedMessage(`gw: status 4021: not a payment error`) {
		t.Error("`status 4021` 被当成 402：裸子串缺 \\b 的老毛病（修复后应为 false）")
	}
}

// D 的大小写：贴上 P1 的同一批样本，额度层不得因大写而翻结论。
func TestF217Quota402IsCaseInsensitive(t *testing.T) {
	for _, msg := range []string{
		`STATUS 402: no credit`,
		`Status 402: no credit`,
		`status 402: no credit`,
	} {
		if !IsQuotaExhaustedMessage(msg) {
			t.Errorf("%q: 大写/首字母大写时额度分类丢失", msg)
		}
	}
}

// D 的语义收窄是刻意的：只认这条错误**自己的**状态码。429 正文回显上游
// "status 402" 不得被重新归类成额度耗尽 —— 与 ClassifyForbidden 同一条原则。
//
// 修复前：markers 里的裸子串 "status 402" 命中 → true（一个 429 被判成额度耗尽，
// 会烧掉一个健康的 provider）。修复后：HTTPStatus=429 → false。
func TestF217Echoed402DoesNotReclassify429(t *testing.T) {
	msg := `status 429: upstream tenant previously said status 402: nope`
	if IsQuotaExhaustedMessage(msg) {
		t.Error("429 正文里回显的上游 status 402 不得被重新归类（只认第一条 status）")
	}
}
