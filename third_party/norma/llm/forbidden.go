package llm

import (
	"regexp"
	"strconv"
	"strings"
)

// status403Re extracts the FIRST HTTP status in the SDK's formatted error text.
//
// R171 introduced the anchored form; F211/R193 made it the single caliber for all
// three layers. The three sites that used to decide "which status does this error
// carry" are now:
//
//	here (llm)          status403Re — `status (\d{3})\b`
//	llmpool/pool.go     statusRe    — `status (\d{3})\b` (asserted equal by
//	                                  llmpool.TestF211StatusCaliberMatchesLLM)
//	server/task_llm.go  llm.HTTPStatus() — no regex of its own since F211
//
// Before F211 they were NOT equal: llmpool's regex lacked the `\b`, so
// "status 40301:" read as 403 there and as nothing here — one error, two verdicts.
// Any change to this pattern must change llmpool's copy in the same commit.
var status403Re = regexp.MustCompile(`status (\d{3})\b`)

// HTTPStatus returns the HTTP status this error carries, or 0 when it carries
// none. It reads only the FIRST "status <code>" occurrence: the SDK formats the
// error as "<prefix>: status <code>: <body>", and bodies routinely quote an
// upstream "status <code>" of their own.
//
// F211/R193: exported so server/task_llm.go can share this caliber instead of
// re-deciding with bare `strings.Contains(s, "status 404")` — the very defect
// R171 fixed here but never back-filled one layer up.
func HTTPStatus(err error) int {
	if err == nil {
		return 0
	}
	m := status403Re.FindStringSubmatch(strings.ToLower(err.Error()))
	if m == nil {
		return 0
	}
	code, _ := strconv.Atoi(m[1])
	return code
}

// isForbiddenStatus reports whether THIS error's status is 403 (not whether the
// text happens to contain "status 403" somewhere in a nested body).
//
// F211/R193: permanent.go's IsThinkingModeRejected used the bare substring
// "status 403" as a transient marker, so a genuine thinking-mode rejection whose
// body quoted an upstream 403 silently lost its one fallback call. Reading the
// error's own status is what makes that layer agree with ClassifyForbidden.
func isForbiddenStatus(err error) bool { return HTTPStatus(err) == 403 }

// F202 · 403 的三分类。
//
// 为什么需要它：F201(R164 缺口④)因为「403 可能是临时封禁/网关拦截」把整个 403
// 移出了永久清单，但**同一个 403 在重试层** server.isRetryableStreamError 仍被
// 整族列为「不重试」。两处对同一个状态给出相反结论，而这处分裂的代价是可测的：
//
//	startup-restore.log: 66 个 block-group 各重发同一个 403 共 8 次，间隔 10 分钟，
//	                     全程无一次成功（SUBSCRIPTION_NOT_FOUND / permission_error）
//	startup-b13.log:     配置 "11"/"opencode" 的 403(model routing not supported /
//	                     subscription required) 直接熔断
//
// 「403 是临时的」这个假设在生产里一次都没被证实：全部 7 个日志文件中
// temporarily banned / temporary ban / WAF / captcha 的出现次数都是 0，而实测到的
// 403 正文全是「人修才会变」的鉴权/订阅事实。所以 403 不能整族定性，只能看正文。
//
// 三类（优先级自上而下）：
//  1. ForbiddenTransient —— 正文自己说了这是会自行恢复的状态（temporarily banned /
//     WAF / captcha / 限流 / 稍后重试）。F201 的原始理由在这里继续成立，判可重试。
//     **放在最前**，是为了保留 F201 的保守偏向：一个 6 小时 poison 比多花几次重试
//     严重得多，所以正文里任何「临时」证据都优先解释。
//  2. ForbiddenPermanent —— 正文给出的是「人修才会变」的事实（订阅到期/不存在、
//     权限、凭证、密钥无效、模型路由不支持）。重发同一个请求永远不会成功。
//  3. ForbiddenUnknown —— 裸 403（"status 403: forbidden"），正文没有任何语义证据。
//     沿用 F201 的保守姿态：不判永久、不 poison。生产日志里这种裸 403 出现 0 次，
//     它只是给「没有正文的网关」留的兜底。
type ForbiddenKind int

const (
	// ForbiddenUnknown 表示「不是 403」，或是一个没有语义证据的裸 403。
	// 两个调用方对它的处理一致：不因它是 403 就判永久。
	ForbiddenUnknown ForbiddenKind = iota
	// ForbiddenTransient：403 正文描述的是会自行恢复的状态（封禁到期/WAF/限流）。
	ForbiddenTransient
	// ForbiddenPermanent：403 正文描述的是必须有人干预的事实（鉴权/订阅/权限）。
	ForbiddenPermanent
)

func (k ForbiddenKind) String() string {
	switch k {
	case ForbiddenTransient:
		return "transient"
	case ForbiddenPermanent:
		return "permanent"
	default:
		return "unknown"
	}
}

// forbiddenTransient matches wording that says the 403 is a state which clears on
// its own. Every entry is a claim BY THE BODY, never an inference from the status:
// this is what F201 was right about, and it is why it is checked first.
var forbiddenTransient = []string{
	"temporarily banned", "temporary ban", "temporarily blocked", "temporarily suspended",
	"temporarily forbidden", "banned temporarily",
	"waf", "captcha", "cloudflare", "security challenge",
	"rate limit", "rate_limit", "ratelimited", "too many requests", "throttl",
	"try again later", "try again", "please retry", "slow down",
}

// forbiddenPermanent matches wording that describes a fact only a human can change:
// a subscription that expired or was never bought, a permission the key lacks, a
// credential that is invalid, or a route/protocol the account may not use.
//
// Matched ONLY when no transient wording is present (see ClassifyForbidden): a body
// that somehow says both is treated as transient, because the asymmetry of the
// mistakes is not symmetric — retrying a dead request wastes a bounded number of
// calls, while poisoning a temporarily-banned provider blinds it for 6h (R164/F192).
var forbiddenPermanent = []string{
	// 订阅/额度状态（生产实测的三种写法）
	"subscription", "subscribed",
	// 权限/鉴权
	"permission_error", "permission denied", "permissions", "permission",
	"not authorized", "unauthorized", "unauthenticated",
	"access denied", "denied access", "forbidden permanently",
	"invalid api key", "invalid_api_key", "api key is invalid", "incorrect api key",
	"invalid token", "invalid_token", "credential", "bearer token",
	"not entitled", "entitlement",
	// 账号/组织层面的禁用（有别于"临时封禁"，后者的措辞已被 transient 捕获）
	"account is disabled", "account has been disabled", "account suspended",
	"account deactivated", "organization is disabled",
	// 能力/路由层面的确定性拒绝
	"model routing is not supported", "not supported for this account",
	"no access to", "does not have access",
}

// ClassifyForbidden reports what a 403 means, from its body.
//
// Only "status 403" is treated as a 403: the SDK formats errors as
// "<prefix>: status <code>: <body>", and bodies frequently carry their own
// "code=403" / "code":403 strings, so matching a bare "403" would let a 429 whose
// body echoes the number be reclassified (R164 缺口④ was exactly a 429 being
// mistreated; it must not come back through this door).
func ClassifyForbidden(err error) ForbiddenKind {
	if err == nil {
		return ForbiddenUnknown
	}
	s := strings.ToLower(err.Error())
	// R171: decide from THIS error's own HTTP status — the FIRST "status <code>" in
	// the text — not from wherever "status 403" happens to appear. The SDK formats
	// the outer status first (retry.go: "<prefix>: status <code>: <body>"), so a
	// 429/500 whose body quotes an upstream "status 403: subscription required"
	// used to be reclassified as permanent, which is exactly the R164 缺口④
	// regression this file's comment promises cannot come back through this door.
	// `\b` after the digits also keeps "status 40301" from reading as a 403.
	// F211: routed through HTTPStatus so this file and every other layer share ONE
	// implementation of "which status does this error carry".
	if HTTPStatus(err) != 403 {
		return ForbiddenUnknown
	}
	for _, w := range forbiddenTransient {
		if strings.Contains(s, w) {
			return ForbiddenTransient
		}
	}
	for _, w := range forbiddenPermanent {
		if strings.Contains(s, w) {
			return ForbiddenPermanent
		}
	}
	return ForbiddenUnknown
}

// contentSafetyMarkers are the wordings providers use for a MODERATION verdict on
// the request's content, as opposed to a defect in its structure.
//
// Deliberately phrased narrowly: each marker names content ("input/output",
// "content", "prompt") being rejected on grounds of policy or safety. A generic
// "rejected" is NOT here — "request rejected" alone is exactly what a malformed
// body says, and promoting it would re-open F192's retry storm from the side.
var contentSafetyMarkers = []string{
	"inappropriate input/output", // measured in production, F382 (see below)
	"inappropriate content",
	"content security policy",
	"content_policy_violation",
	"content policy",
	"rejected for security reasons", // the production tail of the same message
	"flagged by our safety system",
	"safety system",             // OpenAI: "flagged by our safety system"
	"content management policy", // Azure OpenAI: "rejected by the content management policy"
	"moderation_blocked",
	"output rejected for security",

}

// contentSafetyPolicyWords are the OBJECTS a moderation verdict names: the request
// violated a policy or a guideline, not a schema or a constraint.
//
// R383 P1-1 · the marker list used to contain the bare substring "violat", which
// was wrong in a way that only shows up once you enumerate what else contains it.
// R383 probed 8 structural bodies and EVERY one was misread as moderation, i.e.
// F192's "a malformed request is abandoned after one call" boundary was opened
// from the side:
//
//	violates the JSON schema          violates maxLength
//	constraint violation              unique violation            (a 422!)
//	foreign-key violation             not-null violation
//	type violation                    enum violation
//
// Deleting the marker outright was the first attempt, but R385 then measured the
// OPPOSITE defect: three genuine moderation verdicts stopped being recognised —
//
//	violates OpenAI usage policies
//	violation of OpenAI policies
//	flagged as potentially violating our usage policy
//
// — because the replacement listed only the word order "violates our …". A fixed
// phrase list cannot cover a vocabulary whose middle word is free.
//
// The predicate is therefore a CONJUNCTION, not a longer list: a violation verb
// AND a policy/guideline object. That is precisely the distinction the two failure
// modes turn on — a schema error names a schema, a moderation verdict names a
// policy — and it holds for wordings neither R383 nor R385 thought to try.
var contentSafetyPolicyWords = []string{"polic", "guideline"}

// contentSafetyViolationWords are the verbs/nouns that make it a violation at all.
var contentSafetyViolationWords = []string{"violat"}

// ContentSafetyRejected reports whether err is an upstream CONTENT-MODERATION
// rejection rather than a statement about the request's SHAPE.
//
// F382/R382 · production (startup-b32.log, exp=14, 2026-11-22) hit this twice:
//
//	03:27:35 [compaction] PERMANENT-FAILURE exp=14 round=2045 block=[29812 29852 29853]
//	  status 400: {"error":{"message":"上游返回 400: Inappropriate input/output
//	  rejected for security reasons","type":"invalid_request_error"}}
//	02:50:48 [planner] task 14 规划出错: <the same body>
//
// The compaction arm called poisonBlock, so the block was skipped forever as
// "previously failed permanently" and the context could never shrink — while the
// SAME upstream was accepting the SAME reconstructed request (R382: 200 on 8/8
// probe attempts across two waves). A moderation classifier's verdict is not
// deterministic, so "identical bytes cannot help" does not hold; resending or
// failing over to another provider is the correct response, and condemning the
// block is not.
//
// Callers use it to route the rejection to the retry/failover path instead of the
// permanent one. It intentionally says nothing about WHICH provider produced it —
// moderation policy is per-upstream, which is precisely why failing over is worth
// a call.
func ContentSafetyRejected(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	for _, m := range contentSafetyMarkers {
		if strings.Contains(s, m) {
			return true
		}
	}
	// R383/R385 · the conjunction: a violation verb AND a policy/guideline object.
	// Neither half alone is a verdict — "violates the JSON schema" has the verb but
	// names a schema, while "content policy" alone can appear in an ordinary config
	// error. Both together name a moderation verdict, in any word order and with any
	// middle word ("violates OpenAI usage policies", "flagged as potentially
	// violating our usage policy").
	return containsAny(s, contentSafetyViolationWords) && containsAny(s, contentSafetyPolicyWords)
}

// containsAny reports whether s contains any of the substrings.
func containsAny(s string, subs []string) bool {
	for _, sub := range subs {
		if strings.Contains(s, sub) {
			return true
		}
	}
	return false
}
