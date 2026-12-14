package agent

import (
	"strings"
	"testing"
)

// R386 P2-3 · 「仅增长才告警」这条原则必须贯彻到**负残值**臂。
//
// 缺陷形态：崩溃之前，`case otherFails < 0` 完全不看 delta —— 只要残值为负就每轮报警。
// 但负残值意味着「三个分项之和 > 失败总数」（重复计数）。如果这个重复计数正在**被修正**
// （delta > 0，向零收敛），那会计在愈合，不是新的告警。把它当活跃回归报，就是 F386
// 要消灭的同一个疾病换了个分支。
//
// 生产对照（R386）：`other_fails` 冻结在 305 时旧代码报警 25 次/6h。负残值同理 ——
// 一个稳定的 -2 会每轮报一次，永远不消失。
func TestF386NegativeResidueOnlyWarnsWhenWorsening(t *testing.T) {
	l := newF386Ledger()
	const exp int64 = 91

	// 制造负残值：failed=2，但三个分项解释 5（> 2）⇒ other_fails = -3。
	// 第一次出现就是恶化（从 0 到 -3），必须告警。
	_, _, _, _, w1 := l.record(f240Round{
		expID: exp, mode: "major", folded: 1, failed: 2,
		budgetKilled: 3, blockTimedOut: 1, upstreamRejected: 1,
		elapsed: f386Exhausted(),
	})
	if !strings.Contains(w1, "归因分项之和") {
		t.Fatalf("负残值首次出现时必须告警，实际: %q", w1)
	}
	if !strings.Contains(w1, "本轮恶化 3") {
		t.Fatalf("告警未报出恶化幅度 3：%q", w1)
	}

	// 第二轮：分项不变、failed 也不变 ⇒ other_fails 仍是 -3，delta = 0。
	// 冻结的负残值不得告警（与冻结的正残值同一条规则）。
	_, _, _, _, w2 := l.record(f240Round{
		expID: exp, mode: "major", folded: 1, failed: 0,
		elapsed: f386Exhausted(),
	})
	if strings.Contains(w2, "归因分项之和") {
		t.Fatalf("冻结的负残值仍然告警（本轮无新增恶化）：%q", w2)
	}

	// 第三轮：failed 增加 2 ⇒ other_fails 从 -3 升到 -1（delta = +2，向零收敛）。
	// 会计在**愈合**，不是新的告警 —— 但「仍有重复计数」这件事要靠 fail_detail 保持可见。
	_, _, detail3, _, w3 := l.record(f240Round{
		expID: exp, mode: "major", folded: 1, failed: 2,
		elapsed: f386Exhausted(),
	})
	if strings.Contains(w3, "归因分项之和") {
		t.Fatalf("负残值收敛（-3 → -1）时不该告警：%q", w3)
	}
	if !strings.Contains(detail3, "other_fails:-1") {
		t.Fatalf("收敛后的负残值必须仍在 fail_detail 里可见：%s", detail3)
	}
}

// 阴性对照：负残值**继续恶化**（delta < 0）时必须告警 —— 不要把「只看 delta」
// 写成「负残值一律不报」。
func TestF386NegativeResidueStillWarnsWhenWorsening(t *testing.T) {
	l := newF386Ledger()
	const exp int64 = 92

	// failed=4，分项解释 2 ⇒ other_fails = +2（正残值，先建立基线）。
	_, _, _, _, _ = l.record(f240Round{
		expID: exp, mode: "major", folded: 1, failed: 4,
		budgetKilled: 2, elapsed: f386Exhausted(),
	})

	// 第二轮：failed 不增（0），但分项解释 +6 ⇒ other_fails = 2 - 6 = -4（恶化）。
	_, _, _, _, w2 := l.record(f240Round{
		expID: exp, mode: "major", folded: 1, failed: 0,
		blockTimedOut: 6, elapsed: f386Exhausted(),
	})
	if !strings.Contains(w2, "归因分项之和") {
		t.Fatalf("负残值恶化时必须告警，实际: %q", w2)
	}
}
