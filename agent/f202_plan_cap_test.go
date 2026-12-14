package agent

import "testing"

// F202: R169 的 §4-c 修复只做了一半。
//
// R169 把裸 "plan" 的上限匹配收窄成「必须跟强耗尽词」，但把新增的 `exceed`/`reached`
// 也算作强耗尽词，于是普通句子继续被判成额度耗尽：
//
//	"Plan A exceeded the host budget"      → 判耗尽（修前为 false，R169 引入）
//	"the migration plan exceeded the timebox" → 判耗尽（修前为 false，R169 引入）
//
// 这是 R169 修复本身要防的镜像伤害：把健康的 provider 从链上转走。exceed/reached/
// 上限 这些词在描述**排期、预算、端口**的普通文本里同样会出现，所以裸 "plan" 分支
// 只保留 unmistakable 的耗尽动词（耗尽/用尽/用完/exhaust/used up）。
// 强名词分支（token plan / plan quota / allowance / subscription）仍带 exceeded，
// R169 想修的 "Token plan allowance exceeded" 不受影响。
func TestF202BarePlanDoesNotMatchOrdinaryProse(t *testing.T) {
	for _, m := range []string{
		"Plan A exceeded the host budget",
		"the migration plan exceeded the timebox",
		"The deployment plan exceeded its schedule",
		"rollout plan reached 80 percent",
		"Plan B reached its deployment target",
	} {
		if IsQuotaExhaustedMessage(m) {
			t.Errorf("普通文本被误判为额度耗尽（会把健康 provider 从链上转走）: %q", m)
		}
	}
}

// 护栏：收窄裸 "plan" 分支不得吃掉 R169 真正要修的那一类英文措辞。
func TestF202StrongPlanNounsStillDetectExceeded(t *testing.T) {
	for _, m := range []string{
		`{"type":"rate_limit_error","message":"Token plan allowance exceeded"}`,
		"your plan quota was exceeded",
		"token plan has been exceeded, please upgrade",
		"usage allowance exceeded",
		"subscription quota exceeded",
		"plan 的用量上限已用尽",
	} {
		if !IsQuotaExhaustedMessage(m) {
			t.Errorf("真正的额度耗尽必须仍判耗尽（否则退回 F198）: %q", m)
		}
	}
}