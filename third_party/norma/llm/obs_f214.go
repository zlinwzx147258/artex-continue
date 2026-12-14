package llm

import "strings"

// =============================================================================
// F214 / R198 · 403 分类的「为什么」——只读旁路，不改分类语义
//
// R198 缺口 3：「status 403 只记录上游状态码，未记录触发请求与正文分类；
// ClassifyForbidden 在 B18 出现 0 行」。
//
// ClassifyForbidden 只回答「是三类中的哪一类」。要回答「凭什么这么判」，日志还需要
// **命中的那个关键词**。为了不碰 F211 正在定稿的 forbidden.go，这里新增一个只读的
// 旁路 ClassifyForbiddenDetail：
//
//   - 状态码必须来自 llm.HTTPStatus（F211 导出的唯一口径），绝不自己写正则 ——
//     否则就重新引入 R193 那类「同一条错误、两种状态码」的分裂。
//   - 词表直接复用包内已有的 forbiddenTransient / forbiddenPermanent，不放副本。
//   - 判定顺序与 ClassifyForbidden 完全一致（transient 优先，其次 permanent，
//     都没有则是裸 403）。
//
// 与 ClassifyForbidden 的一致性由 obs_f214_test.go 的穷举一致性测试守着：
// 任何一个词表条目或边界样本上，Detail().Kind 都必须等于 ClassifyForbidden。
// =============================================================================

// ForbiddenDetail 是一次 403 分类的完整证据，仅供日志/诊断使用。
type ForbiddenDetail struct {
	// Kind 与 ClassifyForbidden 的返回值逐值相同。
	Kind ForbiddenKind
	// Status 是这条错误自身携带的 HTTP 状态码（0 表示没有）。
	Status int
	// Matched 是正文里命中的第一个词表条目；空串表示没有命中任何措辞
	// （即裸 403，Kind == ForbiddenUnknown）。
	Matched string
}

// ClassifyForbiddenDetail 报告 403 的三分类**以及**做出该判断的证据。
//
// 它不替代 ClassifyForbidden，也不改变任何调用方的决策：两者必须始终一致。
func ClassifyForbiddenDetail(err error) ForbiddenDetail {
	if err == nil {
		return ForbiddenDetail{}
	}
	status := HTTPStatus(err)
	detail := ForbiddenDetail{Status: status}
	// 与 ClassifyForbidden 同一条门槛：只有这条错误**自己的**状态码是 403 才进入
	// 三分类；正文里引用的上游 "status 403" 不算。
	if status != 403 {
		return detail
	}
	s := strings.ToLower(err.Error())
	// 顺序即优先级，与 ClassifyForbidden 一致：任何「临时」证据优先解释，
	// 因为把一个临时封禁的 provider 当成永久故障的代价更高（F202/R164）。
	for _, w := range forbiddenTransient {
		if strings.Contains(s, w) {
			detail.Kind = ForbiddenTransient
			detail.Matched = w
			return detail
		}
	}
	for _, w := range forbiddenPermanent {
		if strings.Contains(s, w) {
			detail.Kind = ForbiddenPermanent
			detail.Matched = w
			return detail
		}
	}
	// 裸 403：正文没有任何语义证据。沿用 F201 的保守姿态，不判永久。
	detail.Kind = ForbiddenUnknown
	return detail
}
