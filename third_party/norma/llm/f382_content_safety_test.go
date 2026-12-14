package llm

import (
	"errors"
	"testing"
)

// F382 / R382 · the production blocker was a 400 whose body is an upstream
// CONTENT-MODERATION verdict, not a statement about the request's shape:
//
//	status 400: {"error":{"message":"上游返回 400: Inappropriate input/output
//	  rejected for security reasons","type":"invalid_request_error"}}
//
// Both markers the permanent arm keys on (HTTPStatus 400, and the literal
// "invalid_request_error") are present, so F192 condemned the request and the
// compactor poisoned whole blocks for the full TTL. R382 then re-sent the SAME
// reconstructed blocks and got 200 on 8/8 probe attempts: the verdict is
// non-deterministic, so the block must go to retry/failover, never to the poison
// table.
//
// The verbatim production string is the fixture for the red case. No paraphrase:
// a classifier this narrow only stays correct if it is pinned to the bytes the
// upstream actually emitted.
const f382ProductionBody = `openai-responses: status 400: {"error":{"message":"上游返回 400: Inappropriate input/output rejected for security reasons","type":"invalid_request_error"}}`

// RED: today's behaviour. The production rejection was classified permanent, and
// that single boolean is what reached poisonBlock (agent) / the breaker
// (compaction.streamSummary) and produced:
//
//	[compaction] PERMANENT-FAILURE ... will NOT be retried
//	[compaction] skip ...: previously failed permanently
func TestF382ContentSafetyIsNotPermanent(t *testing.T) {
	err := errors.New(f382ProductionBody)
	if !ContentSafetyRejected(err) {
		t.Fatal("production moderation body not recognised as a content-safety rejection")
	}
	if IsPermanentRequestError(err) {
		t.Fatal("RED→GREEN not fixed: the moderation 400 is still permanent, so the block " +
			"is still poisoned and the context can never shrink")
	}
}

// The predicate must fire on the marker vocabulary, not on one exact sentence:
// providers word moderation differently and a second profile may phrase it its
// own way. Each of these is a genuine moderation verdict.
func TestF382ContentSafetyMarkerFamily(t *testing.T) {
	for _, s := range []string{
		`status 400: {"error":{"message":"Inappropriate content detected","type":"invalid_request_error"}}`,
		`status 400: "content_policy_violation"`,
		`status 400: This request violates our usage policies`,
		`status 400: Your prompt was flagged by our safety system`,
		`status 400: output rejected for security reasons`,
		`status 400: moderation_blocked`,
	} {
		if !ContentSafetyRejected(errors.New(s)) {
			t.Fatalf("moderation wording not recognised: %q", s)
		}
		if IsPermanentRequestError(errors.New(s)) {
			t.Fatalf("moderation wording left permanent: %q", s)
		}
	}
}

// NOT OVERSHOOTING — the whole point of F192 is that a malformed request must be
// abandoned after ONE call instead of being re-sent 321 times. The divert above
// is keyed on content wording only, so a structural 400 keeps the permanent
// verdict. Also pinned: 429 keeps F201's transient reading, and a moderation body
// is never mistaken for a thinking-mode rejection (which would spend the F192(b)
// fallback call on something clearing the mode cannot fix).
func TestF382StructuralPermFailuresStayPermanent(t *testing.T) {
	for _, s := range []string{
		`openai: status 400: {"error":{"type":"invalid_request_error","message":"unknown parameter: foo"}}`,
		`status 400: {"error":{"message":"unsupported_parameter: max_tokens","type":"invalid_request_error"}}`,
		`status 422: {"error":{"message":"messages[0].role is required"}}`,
		`status 401: invalid api key`,
	} {
		if ContentSafetyRejected(errors.New(s)) {
			t.Fatalf("structural error misread as moderation: %q", s)
		}
		if !IsPermanentRequestError(errors.New(s)) {
			t.Fatalf("structural error stopped being permanent (fix overshot): %q", s)
		}
	}
}

// R383 P1-1 · 「结构性错误不得被读成内容审核」这条边界，不能用**四个**样本证明。
//
// 上一版的 marker 表里有一条裸的子串 `"violat"`，而这四个样本**一个都不含**它 ——
// 于是「边界被测试钉住」这句话在事实上不成立：R383 用 8 个含 violat 的结构性正文
// 逐条实测，全部被误判为审核拒绝，F192 的「畸形请求一次就放弃」边界从侧面被打开。
//
// 下面的样本是**穷举**那 8 条的回归保护。它们都含 violate/violation，但违规对象是
// schema / 约束 / 类型 —— 结构事实，不是内容政策。判据一旦重新变宽，这里立刻红。
func TestR383ViolationWordingsStayStructural(t *testing.T) {
	for _, s := range []string{
		`openai: status 400: {"error":{"message":"violates the JSON schema","type":"invalid_request_error"}}`,
		`openai: status 400: violates maxLength`,
		`openai: status 400: constraint violation`,
		`openai: status 422: unique violation`,
		`openai: status 400: foreign-key violation`,
		`openai: status 400: not-null violation`,
		`openai: status 400: type violation`,
		`openai: status 400: enum violation`,
	} {
		if ContentSafetyRejected(errors.New(s)) {
			t.Fatalf("structural violation misread as moderation (F192 boundary re-opened): %q", s)
		}
	}
}

// 反向：**内容政策**意义上的 violation 必须仍然被识别。
//
// 收窄 marker 的正确性由两侧共同定义 —— 只测「不误伤」会退化成「什么都不匹配」
// 也能通过的假绿。这里的每一条都是供应商真实用过的措辞。
//
// R385 · 第一版收窄（只列 "violates our …" 这一种词序）实测漏掉 3 条真实审核措辞：
//
//	violates OpenAI usage policies
//	violation of OpenAI policies
//	flagged as potentially violating our usage policy
//
// 中间那个词是自由的，固定短语列表覆盖不了。判据因此改成**合取**：违规动词 AND
// 政策/准则客体。下面的用例覆盖的是「客体之前可以有任意中间词」这个性质。
func TestR383PolicyViolationWordingsStillModeration(t *testing.T) {
	for _, s := range []string{
		`status 400: This request violates our usage policies`,
		`status 400: violation of our usage policies`,
		`status 400: this request violates our policy`,
		`status 400: violation of our policy`,
		`status 400: violates the content policy`,
		`status 400: violation of the content policy`,
		`status 400: rejected by the content management policy`, // Azure OpenAI
		`status 400: your request was flagged by our safety system`,
		// R385 回归：客体之前有自由中间词，R383 的短语列表全部漏掉。
		`status 400: violates OpenAI usage policies`,
		`status 400: violation of OpenAI policies`,
		`status 400: flagged as potentially violating our usage policy`,
		`status 400: request blocked by content policy`,
		`status 400: your request violates our guidelines`,
		`status 400: violation of community guidelines`,
	} {
		if !ContentSafetyRejected(errors.New(s)) {
			t.Fatalf("genuine moderation wording lost by the narrowing: %q", s)
		}
	}
}

// A moderation 400 must not be re-read as a thinking-mode rejection: F192(b) would
// then clear thinking and spend a second call, which cannot fix content.
func TestF382ContentSafetyIsNotThinkingMode(t *testing.T) {
	err := errors.New(f382ProductionBody)
	if IsThinkingModeRejected(err) {
		t.Fatal("moderation 400 misclassified as a thinking-mode rejection")
	}
}

// Guard the nil path every sibling predicate in this tree opens with.
func TestF382ContentSafetyNil(t *testing.T) {
	if ContentSafetyRejected(nil) {
		t.Fatal("nil error reported as a moderation rejection")
	}
	if IsPermanentRequestError(nil) {
		t.Fatal("nil error reported as permanent")
	}
}
