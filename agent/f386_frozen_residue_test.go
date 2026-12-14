package agent

import (
	"strings"
	"testing"
	"time"
)

// F386 · 冻结的历史残值不得每轮冒充活跃回归。
//
// 生产实测（R386，task 14，2026-11-23 00:27–00:49，连续三轮）：
//
//	fail_detail={rounds:47, fails_in_exhausted:350, budget_killed:45, other_fails:305}
//	fail_detail={rounds:48, fails_in_exhausted:353, budget_killed:48, other_fails:305}
//	fail_detail={rounds:49, fails_in_exhausted:356, budget_killed:51, other_fails:305}
//
// other_fails **冻结在 305**，而 budget_killed 在 45→48→51 增长。每新增一个预算
// 杀伤，fails_in_exhausted 与 explainedKnown 同幅增长，残值纹丝不动。
//
// 但旧代码的告警臂是 `case otherFails > 0` —— 它把**同一个** 305 个陈旧失败当作
// 活跃回归，六小时里重复报警 25 次。这与 F380 同型：**一句话断言了证据不支持的事**，
// 而代价是运维被训练成忽略这一行。
//
// 判据：残值只有在**本轮增长**时才是活跃回归的信号。冻结的残值仍然值得知道
// （305 个失败至今没被解释），但它是历史，不是信号，且绝不该出现在 WARN。
func TestF386FrozenResidueDoesNotWarn(t *testing.T) {
	l := newF386Ledger()
	const exp int64 = 14

	// 第 1 轮：制造一个残值。failed=10，三个已知原因只解释 4（预算杀伤 4），
	// 于是 other_fails = 6。
	_, _, detail1, _, warn1 := l.record(f240Round{
		expID: exp, mode: "major", folded: 3, failed: 10,
		blockConc: 3, windowOpen: 1,
		budgetKilled: 4,
		elapsed:      f386Exhausted(),
	})
	if !strings.Contains(detail1, "other_fails:6") {
		t.Fatalf("第一轮未建立残值 6，实际 fail_detail: %s", detail1)
	}
	// 残值**增长**了 ⇒ 这是活跃信号，必须告警。
	if strings.TrimSpace(warn1) == "" {
		t.Fatal("残值首次增长时没有告警：活跃回归被静默了")
	}
	if !strings.Contains(warn1, "TOCTOU") {
		t.Fatalf("window_opens>0 且残值增长，告警应指向 TOCTOU 嫌疑，实际: %s", warn1)
	}

	// 第 2 轮：与其他原因**同幅**增长。failed +3 → 13，budget_killed +3 → 7。
	// other_fails 仍是 13-7 = 6，**没有增长**。
	_, _, detail2, _, warn2 := l.record(f240Round{
		expID: exp, mode: "major", folded: 3, failed: 3,
		blockConc: 3, windowOpen: 1,
		budgetKilled: 3,
		elapsed:      f386Exhausted(),
	})
	if !strings.Contains(detail2, "other_fails:6") {
		t.Fatalf("残值应冻结在 6，实际 fail_detail: %s", detail2)
	}
	// ★ 核心断言：冻结的残值不得出现在 WARN 里。
	if strings.TrimSpace(warn2) != "" {
		t.Fatalf("冻结残值仍然告警（本轮无新增失败无法归因）：%s", warn2)
	}
	// 但残值本身必须仍然可见 —— 完全静默是相反方向的缺陷（真实积压被藏起来）。
	if !strings.Contains(detail2, "other_fails:6") {
		t.Fatalf("残值从 fail_detail 里消失了：%s", detail2)
	}

	// 第 3 轮：残值再次增长（failed +5，只解释 2）。必须重新告警。
	//
	// 注意 windowOpens 是**累积**计数器（st.windowOpens += r.windowOpen），所以这一轮
	// 即使传 windowOpen:0，累计值仍是前面轮次的 2 —— 想验证「window_opens=0」这条
	// 分支必须用**独立的 expID**（见下一个测试），不能用同一台账的第 N 轮。
	_, _, detail3, _, warn3 := l.record(f240Round{
		expID: exp, mode: "major", folded: 2, failed: 5,
		blockConc: 3, windowOpen: 0,
		budgetKilled: 2,
		elapsed:      f386Exhausted(),
	})
	if !strings.Contains(detail3, "other_fails:9") {
		t.Fatalf("第三轮残值应为 9（6+3），实际: %s", detail3)
	}
	if strings.TrimSpace(warn3) == "" {
		t.Fatal("残值再次增长时没有告警：新的活跃回归被吞掉了")
	}
	// 累计 window_opens>0，故走 TOCTOU 嫌疑臂 —— 这是正确的，因为历史轮次确实命中过死 ctx。
	if !strings.Contains(warn3, "TOCTOU 嫌疑") {
		t.Fatalf("残值增长且累计 window_opens>0 时应报 TOCTOU 嫌疑，实际: %s", warn3)
	}
	// 但告警必须只声称**本轮新增**3 个，不能把累计 9 个说成本轮新增。
	if !strings.Contains(warn3, "本轮新增 3") {
		t.Fatalf("告警未区分本轮新增与累计：%s", warn3)
	}
}

// 残值冻结但 **window_opens=0** 时同样不得告警 —— 防止把新判据写成
// 「只有 window_opens 才看 delta」。
func TestF386FrozenResidueSilentRegardlessOfWindow(t *testing.T) {
	l := newF386Ledger()
	const exp int64 = 7

	// 建立残值，window_opens=0（走「需人工复核」那条增长臂）。
	_, _, _, _, w1 := l.record(f240Round{
		expID: exp, mode: "major", folded: 1, failed: 8,
		budgetKilled: 2, elapsed: f386Exhausted(),
	})
	if strings.TrimSpace(w1) == "" {
		t.Fatal("残值增长时没有告警")
	}
	// 同幅增长，残值冻结。
	_, _, _, _, w2 := l.record(f240Round{
		expID: exp, mode: "major", folded: 1, failed: 4,
		budgetKilled: 4, elapsed: f386Exhausted(),
	})
	if strings.TrimSpace(w2) != "" {
		t.Fatalf("冻结残值（window_opens=0）仍然告警：%s", w2)
	}
}

// 完全归因（残值 = 0）时保持原有「非回归」文案，本修复不得改变它。
func TestF386FullyAttributedStillSaysNonRegression(t *testing.T) {
	l := newF386Ledger()
	_, _, _, _, warn := l.record(f240Round{
		expID: 21, mode: "major", folded: 5, failed: 5,
		budgetKilled: 3, blockTimedOut: 2,
		elapsed: f386Exhausted(),
	})
	if !strings.Contains(warn, "非回归") {
		t.Fatalf("全部有明确归因时应报「非回归」，实际: %s", warn)
	}
	if strings.Contains(warn, "TOCTOU 嫌疑") {
		t.Fatalf("全部归因却报了 TOCTOU 嫌疑：%s", warn)
	}
}

// f386Exhausted 是「跑满预算」的 elapsed，用默认阈值而非硬编码 300s。
func f386Exhausted() time.Duration { return defaultF240ExhaustedElapsed + time.Second }

// newF386Ledger 构造一个测试专用台账：cadence 设为 0（每轮都发 summary），
// 阈值用生产默认，避免依赖环境的 ARTEX_* 变量。
func newF386Ledger() *f240Ledger {
	return &f240Ledger{
		byExp:   map[int64]*f240ExpStat{},
		enabled: true,
		thresh:  defaultF240ExhaustedElapsed,
		every:   0,
	}
}
