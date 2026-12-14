package agent

import "testing"

// R169: two confirmed defects in planCapExhausted.
//
// (a) FALSE NEGATIVE — Latin "exceeded" was never in the exhaustion vocabulary.
// The alternatives listed 用量上限/耗尽/用尽/exhaust/reached/used up but not
// "exceed", so the most common English spelling of a dead allowance fell through
// to "neither" and no quota failover happened: the exact F198 bug, still open for
// English providers ("Token plan allowance exceeded").
//
// (b) FALSE POSITIVE — a BARE "plan" followed by the bare noun 上限 matched any
// ordinary sentence that merely mentions a plan and a cap ("Plan B 的服务上限").
// That rotates the chain away from a healthy provider, the mirrored harm the
// regex comment already warns about. The fix keeps bare-上限 matching only for
// STRONG plan nouns (套餐 / token plan / plan quota / allowance / subscription),
// and requires bare "plan" to be followed by a strong exhaustion word.
func TestR169PlanCapExhaustedEnglishExceeded(t *testing.T) {
	positive := []string{
		`{"error":{"type":"rate_limit_error","message":"Token plan allowance exceeded"}}`,
		`your plan quota was exceeded`,
		`token plan has been exceeded, please upgrade`,
		`usage allowance exceeded`,
		`subscription quota exceeded`,
	}
	for _, m := range positive {
		if !IsQuotaExhaustedMessage(m) {
			t.Errorf("exhausted plan not classified as quota for %q (F198 false negative on \"exceeded\")", m)
		}
	}
}

func TestR169PlanCapExhaustedBarePlanNounIsNotEnough(t *testing.T) {
	negative := []string{
		`Plan B 的服务上限`,
		`the plan has an upper limit of 20 hosts`,
		`plan 的端口上限是 100`,
	}
	for _, m := range negative {
		if IsQuotaExhaustedMessage(m) {
			t.Errorf("ordinary prose mentioning a plan misclassified as exhausted quota for %q", m)
		}
	}
}
