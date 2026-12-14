package agent

import "testing"

// R171 · 审查员自写（不复用 F202 用例）。
//
// F202 给 planCapExhausted 的「强名词」分支加了 `cap` 后缀：
//
//	plan[_\s-]*(?:quota|allowance|subscription|cap)
//
// 但 `cap` 后面没有词边界，于是 `plan capacity` 里的 "plan cap" 也算命中强名词：
// 后面的 `[^\n]{0,40}` 吃掉 "acity is fine but we "，再由 `exceed` 收尾。结果是
// **普通散文被判成「套餐额度耗尽」** —— 正是该注释块自己警告的镜像伤害
// （"the migration plan exceeded the timebox" 那一类），也是 F202 声称已经修好的
// §4-c 同款错误，只是换了个词进去。
//
// 影响：IsQuotaExhaustedMessage 返回 true 会让调用方把 provider 判定为配额耗尽、
// 从链上轮换掉 —— 一个健康的 provider 因为一句「计划容量超出预期」被烧掉。
func TestR171PlanCapacityIsNotAPlanCap(t *testing.T) {
	sentences := []string{
		"the plan capacity is fine but we exceeded the budget",
		"plan capacity exceeded expectations in the review",
		"the migration plan capacity reached its target",
	}
	for _, m := range sentences {
		if IsQuotaExhaustedMessage(m) {
			t.Errorf("ordinary prose about plan capacity must not be a quota exhaustion: %q", m)
		}
	}
}

// 对照组：R169 真正要修的 5 个用例 + F198 的生产正文，一个都不能退化。
func TestR171RealPlanCapExhaustionStillDetected(t *testing.T) {
	positive := []string{
		"Token plan allowance exceeded",
		"your plan quota was exceeded",
		"token plan has been exceeded, please upgrade",
		"usage allowance exceeded",
		"subscription quota exceeded",
		`anthropic: status 429: {"type":"rate_limit_error","message":"已达到 Token Plan 用量上限：请升级"}`,
		// a genuine "plan cap" still works when followed by a real exhaustion word
		"plan cap exhausted",
		"plan cap reached",
	}
	for _, m := range positive {
		if !IsQuotaExhaustedMessage(m) {
			t.Errorf("genuine plan-cap exhaustion must still be detected: %q", m)
		}
	}
}