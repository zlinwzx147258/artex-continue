package agent

// F287/R349: 负残留必须是一等判据，不能静默落入"健康"分支。
//
// 这个文件补的正是 R354 指出的空白：F287 的三处钳制（detail 追加 ⚠、WARN 首臂、
// summary 追加）此前【没有任何测试构造过 otherFails<0】。而它要修的恰是
// 「矛盾被报告为健康」—— 如果这条新分支本身不被验证，修复就等于自称完成。
//
// 为什么这个形状会真实发生：f240Ledger 的分项（budgetKilled / blockTimedOut /
// upstreamRejected）与总数（failsExhausted）来自【不同的记账点】。F252 引入
// budgetKilled 时按"失败归因"分类，F261 又补了两个分项；每一次都是往分子里加
// 一项，而分母仍由 `stats.setBlocks` 的另一处路径给出。只要有一处重复计入
// （同一个失败同时被算进两个桶），分子就会超过分母，残差转负 —— 此时
// `case otherFails > 0` 全线失效，switch 落到 `case st.failsExhausted > 0`，
// 而那个分支的措辞是「非回归：全部有明确归因 / 未解释=0」。
//
// 三条不变量，逐条断言：
//  ① fail_detail 行里必须出现 ⚠ 与负残留数值 —— 因为运维通常只 grep 这一行；
//  ② warn 必须是"观测异常"措辞，且【不得】出现 "TOCTOU" 之外的归因断言；
//  ③ warn 不得包含"非回归"/"未解释=0"这类健康措辞。

import (
	"strings"
	"testing"
	"time"
)

// TestF287NegativeResidueIsAVerdict 构造一次真实的重复计数：
// fails_in_exhausted=10，但三个分项之和=12 ⇒ 残留 -2。
func TestF287NegativeResidueIsAVerdict(t *testing.T) {
	l := f248NewF240Ledger(t, 290*time.Second)

	// 一个跑满预算的轮：failed 总数 10，但归因分项给了 12。
	// 直接调用 record 无法注入"分项之和 > 总数"，因为 record 自己算 otherFails。
	// 因此这里经 f240Round 的失败计数入口注入，再断言渲染结果。
	//
	// 记账口径（f240_observe.go f240Round）：
	//   failed               → failsExhausted（当轮 elapsed >= 门槛）
	//   budgetKilled         → 预算杀死的子集
	//   blockTimedOut        → 块超时子集
	//   upstreamRejected     → 上游永久拒绝子集
	// 三个子集之和 > failed 即为重复计数。
	_, fails, detail, _, warn := l.record(f240Round{
		expID: 1, mode: "major",
		failed:      10,
		budgetKilled: 6, blockTimedOut: 4, upstreamRejected: 2, // 6+4+2 = 12 > 10
		elapsed:      5 * time.Minute, // 跑满预算 ⇒ 计入 failsInExhausted
		blockConc:    3,
	})

	if fails != 10 {
		t.Fatalf("fails_in_exhausted 应保持总数 10，得到 %d", fails)
	}

	// ① fail_detail 行必须自曝矛盾（运维只 grep 这一行）
	if !strings.Contains(detail, "other_fails:-2") {
		t.Errorf("fail_detail 必须写出负残留 -2（否则被读成「3 explained of 10」）：%s", detail)
	}
	if !strings.Contains(detail, "⚠") {
		t.Errorf("fail_detail 必须有 ⚠ 标记：%s", detail)
	}

	// ② warn 必须是"观测异常"，不能是 TOCTOU 归因
	if warn == "" {
		t.Fatal("负残留必须报警，不能沉默")
	}
	if !strings.Contains(warn, "观测异常") {
		t.Errorf("warn 必须点明「观测异常」：%q", warn)
	}

	// ③ 绝不能出现健康措辞 —— 这正是 R349 指出的「矛盾被报告为健康」
	for _, healthy := range []string{"非回归", "未解释=0", "全部有明确归因"} {
		if strings.Contains(warn, healthy) {
			t.Errorf("负残留绝不能被报告为健康（出现 %q）：%q", healthy, warn)
		}
	}

	// ④ 必须点名重复计数这个具体根因，而不是泛泛说"有问题"
	if !strings.Contains(warn, "重复计数") {
		t.Errorf("warn 必须点明「重复计数」：%q", warn)
	}
	// ⑤ 三个分项与总和的数值都要出现，使读者能自己核对算术
	for _, want := range []string{"12", "10", "-2"} {
		if !strings.Contains(warn, want) {
			t.Errorf("warn 必须包含数值 %s 以便核对算术：%q", want, warn)
		}
	}
}

// TestF287FragmentAppearsOnceFoldedScenarios：三个分项之【和】等于总数
// （合法的互斥划分）时，绝不能触发负残留报警 —— 这是上一条的对照。
func TestF287NonNegativeResidueStaysSilent(t *testing.T) {
	l := f248NewF240Ledger(t, 290*time.Second)

	_, _, detail, _, warn := l.record(f240Round{
		expID: 2, mode: "major",
		failed:      10,
		budgetKilled: 6, blockTimedOut: 2, upstreamRejected: 2, // 6+2+2 = 10，恰好用完
		elapsed:      5 * time.Minute,
		blockConc:    3,
	})

	if strings.Contains(detail, "other_fails:-") || strings.Contains(detail, "⚠") {
		t.Errorf("分项之和等于总数时不得报矛盾：%s", detail)
	}
	if strings.Contains(warn, "观测异常") {
		t.Errorf("分项之和等于总数时不得报观测异常：%q", warn)
	}
}

// TestF287PositiveResidueIsStillNotAVerdict：正的残留仍走原三分支语义
// （"无已知原因可解释"），不能被这次改动顺手改成别的结论。
func TestF287PositiveResidueKeepsOldMeaning(t *testing.T) {
	l := f248NewF240Ledger(t, 290*time.Second)

	_, _, detail, _, warn := l.record(f240Round{
		expID: 3, mode: "major",
		failed:      10,
		budgetKilled: 6, blockTimedOut: 2, upstreamRejected: 0, // 残留 +2
		elapsed:      5 * time.Minute,
		blockConc:    3,
	})

	if !strings.Contains(detail, "other_fails:2") {
		t.Errorf("正残留必须是 2：%s", detail)
	}
	if strings.Contains(detail, "⚠") {
		t.Errorf("正残留不是矛盾，不该带 ⚠：%s", detail)
	}
	if strings.Contains(warn, "观测异常") {
		t.Errorf("正残留不该报观测异常：%q", warn)
	}
}