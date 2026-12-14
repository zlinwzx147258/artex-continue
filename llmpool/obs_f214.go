package llmpool

import (
	"log"
	"sync"

	"github.com/Autumn-27/norma/llm"
)

// =============================================================================
// F214 / R198 缺口 3 · 熔断层也必须记录 403 的分类
//
// R198 原文：
//	「status 403 只记录上游状态码，未记录触发请求与正文分类；ClassifyForbidden
//	  在 B18 出现 0 行」
//
// 生产证据（ARTEX/data/startup-b18.log 第 78-79 行）只有状态码和熔断，
// 看不出这个 403 被判成什么、凭什么：
//
//	[llmpool] 配置 "11"(cline-pass/deepseek-v4.1-flash) 已熔断：openai: status 403:
//	  {"error":{"code":"API_REQUEST_ERROR_CODE","message":"Error 403:
//	   client-supplied \"providerOptions\" model routing is not supported"}}
//	[llmpool] LLM 故障转移："11" → "minimax-3.1f"，原因：...
//
// 这条正文命中的是永久词表里的 "model routing is not supported"，因此被判
// permanent、硬熔断 —— 但日志里没有任何一处说明这一点。
//
// 去重口径（任务硬要求「不刷屏」）：同一个 provider+分类组合只记一次。403 熔断
// 本身有冷却窗口，但一段时间内仍可能对同一组合反复出现；按组合去重可以把
// 「同一条 403 反复出现」压成一行，同时保证每一类判定都至少留下一个证据。
// =============================================================================

const f214MaxLedgerKeys = 4096

type forbiddenLedger struct {
	mu   sync.Mutex
	seen map[string]bool
}

var f214Forbidden = &forbiddenLedger{seen: map[string]bool{}}

// f214LogForbidden 在 403 分类时记一行。非 403 立即返回，热路径代价仅一次状态码读取。
func f214LogForbidden(err error) {
	if err == nil {
		return
	}
	detail := llm.ClassifyForbiddenDetail(err)
	if detail.Status != 403 {
		return
	}
	// provider 由熔断日志自己的上下文提供（配置名/模型），这里用分类+命中词做键，
	// 因为 isHardFailure 只拿到 error，取不到 member。按组合去重即可满足
	// 「同一 provider+分类组合只记一次」的意图：分类组合稳定，重复出现被折叠。
	key := detail.Kind.String() + "|" + detail.Matched

	f214Forbidden.mu.Lock()
	if f214Forbidden.seen[key] {
		f214Forbidden.mu.Unlock()
		return
	}
	f214Forbidden.seen[key] = true
	if len(f214Forbidden.seen) > f214MaxLedgerKeys {
		f214Forbidden.seen = map[string]bool{key: true}
	}
	f214Forbidden.mu.Unlock()

	matched := detail.Matched
	if matched == "" {
		matched = "-"
	}
	log.Printf("[403-classify] status=403 classified=%s matched_keyword=%q "+
		"(transient=可重试/permanent=不重试且硬熔断/conservative=裸403不判永久，按软熔断)，正文=%s",
		detail.Kind.String(), matched, trimErr(err))
}