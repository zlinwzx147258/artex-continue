package agent

import (
	"strings"
	"testing"
)

// R389 P2-2 · cadence summary 也不得把「历史残值」装扮成实时告警。
//
// F386 修掉了 WARN 层的「冻结残值每轮报警」，但 cadence summary（每 10 分钟一次的
// 轮次台账行）**仍然无条件**给 `otherFails < 0` 加 ⚠️。那是同一个疾病在上一层：
// 运维读到的仍是「观测异常」，而实际上这个残值可能已经好几轮没动了。
//
// 判据与 WARN 层一致：只有**本轮恶化**才是 ⚠️；冻结/愈合状态只陈述数字事实
// （「重复计数仍在，详见 fail_detail」），不加警报符号。
func TestR389CadenceSummaryOnlyWarnsOnWorsening(t *testing.T) {
	l := newF386Ledger()
	const exp int64 = 95

	// 第 1 轮：建立负残值（failed=2，分项解释 5 ⇒ other_fails=-3），恶化。
	_, _, _, s1, _ := l.record(f240Round{
		expID: exp, mode: "major", folded: 1, failed: 2,
		budgetKilled: 3, blockTimedOut: 1, upstreamRejected: 1,
		elapsed: f386Exhausted(),
	})
	if !strings.Contains(s1, "⚠️ 观测异常") {
		t.Fatalf("负残值首次恶化时 cadence summary 应带 ⚠️，实际: %q", s1)
	}
	if !strings.Contains(s1, "本轮恶化 3") {
		t.Fatalf("cadence summary 未报出恶化幅度：%q", s1)
	}

	// 第 2 轮：分项与 failed 都不变 ⇒ 残值冻结在 -3，delta=0。
	// cadence summary 仍要报出这个数字（重复计数仍存在），但**不得**带 ⚠️。
	_, _, _, s2, _ := l.record(f240Round{
		expID: exp, mode: "major", folded: 1, failed: 0,
		elapsed: f386Exhausted(),
	})
	if strings.Contains(s2, "⚠️ 观测异常") {
		t.Fatalf("冻结的负残值仍带 ⚠️（与 WARN 层的 F386 判据矛盾）：%q", s2)
	}
	if !strings.Contains(s2, "本轮未恶化") {
		t.Fatalf("冻结状态应显式说明「本轮未恶化」：%q", s2)
	}
	// 数字本身必须仍然可见 —— 完全静默是相反方向的缺陷（真实重复计数被藏起来）。
	if !strings.Contains(s2, "负残留 -3") {
		t.Fatalf("残值数字从 cadence summary 里消失了：%q", s2)
	}
}

// 阴性对照：愈合（-3 → -1）同样不是告警。
func TestR389CadenceSummarySilentOnHealing(t *testing.T) {
	l := newF386Ledger()
	const exp int64 = 96

	// 建立 -3。
	_, _, _, _, _ = l.record(f240Round{
		expID: exp, mode: "major", folded: 1, failed: 2,
		budgetKilled: 3, blockTimedOut: 1, upstreamRejected: 1,
		elapsed: f386Exhausted(),
	})
	// 第二轮 failed +2 ⇒ other_fails 从 -3 变 -1（delta=+2，向零收敛）。
	_, _, _, s2, _ := l.record(f240Round{
		expID: exp, mode: "major", folded: 1, failed: 2,
		elapsed: f386Exhausted(),
	})
	if strings.Contains(s2, "⚠️ 观测异常") {
		t.Fatalf("愈合中的负残值不应告警（会计在修复，不是新问题）：%q", s2)
	}
}
