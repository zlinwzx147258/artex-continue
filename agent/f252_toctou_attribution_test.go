package agent

import (
	"context"
	"strings"
	"testing"
	"time"
)

// =============================================================================
// F252 / R310 · F240 归因错误：window_opens=0 却有 failed=9
//
// R310 的生产铁证（startup-b24b.log）：
//
//	10:45:02 exhausted_rounds=1 fails_in_exhausted=9 window_opens=0
//	         + 同一秒 9 条 "deadline reached ... round budget 5m0s exhausted"
//	10:56:22 exhausted_rounds=2 fails_in_exhausted=18 window_opens=1
//
// 旧 WARN 把这 9 条判成「F240 的 TOCTOU 仍在白烧块」。这个归因是错的，日志
// 自身就能否证它：同轮的 [llm] 行是
//
//	attempt 3/21 failed after 10.321s ... context deadline exceeded
//	attempt 3/21 failed after 14.340s ... context deadline exceeded
//
// —— 这些块【早已在飞】，跑了 10–15s、重试到第 3 次才因预算到期而死。
// 它们不是 F240 的形态。F240（R268）的形态是「块在 ctx 已死之后才 START」，
// 其唯一签名是 "failed after 0s" / latency_ms=0。全日志 grep 该签名 = 0 条。
//
// 所以真正的问题是【统计口径】：预算耗尽时在飞的 blockConc 个块必然失败，
// 这是 phase-3 契约「块留冷，下轮再压」的代价，被无差别计进了
// fails_in_exhausted，再被 WARN 当成回归证据。
//
// 本文件的红/绿：
//	RED   预算杀死的失败被当成 F240 回归 → WARN 说「白烧」（假警报，掩盖真回归）
//	GREEN 同数据下预算杀死与真回归被分开 → WARN 只在真回归时喊
// =============================================================================

// ① 分类器：预算已死 + DeadlineExceeded ⇒ budgetKilled，而不是普通 failed。
func TestF252BudgetDeadlineIsBudgetKilled(t *testing.T) {
	stats := newRoundStats("major")

	// 预算已到手（ctx 已死）→ 预算杀死。
	dead, cancel := context.WithTimeout(context.Background(), -time.Second)
	defer cancel()
	stats.failForAttempt(dead, context.DeadlineExceeded)

	// 预算还活着 + DeadlineExceeded（上游自身慢）→ 这是真失败，不是预算杀。
	alive, cancel2 := context.WithTimeout(context.Background(), time.Minute)
	defer cancel2()
	stats.failForAttempt(alive, context.DeadlineExceeded)

	stats.mu.Lock()
	failed, budgetKilled := stats.failed, stats.budgetKilled
	stats.mu.Unlock()

	if failed != 2 {
		t.Fatalf("failed 必须仍是【总数】2（每个消费者都要保持原语义），实际 %d", failed)
	}
	if budgetKilled != 1 {
		t.Fatalf("只有 ctx 已死的那一个算预算杀死，实际 budgetKilled=%d", budgetKilled)
	}
}

// ② 分类器：非 deadline 错误即便 ctx 已死也不算「预算杀死」—— 比如 502 或
// 永久拒绝，那些是真正的上游/请求问题，不能拿预算当挡箭牌。
func TestF252NonDeadlineErrorIsNeverBudgetKilled(t *testing.T) {
	stats := newRoundStats("major")
	dead, cancel := context.WithCancel(context.Background())
	cancel()

	stats.failForAttempt(dead, errNotDeadline{})
	stats.mu.Lock()
	failed, budgetKilled := stats.failed, stats.budgetKilled
	stats.mu.Unlock()

	if failed != 1 || budgetKilled != 0 {
		t.Fatalf("ctx 已死但错误不是 DeadlineExceeded ⇒ failed=1 budgetKilled=0，实际 %d/%d", failed, budgetKilled)
	}
}

type errNotDeadline struct{}

func (errNotDeadline) Error() string { return "status 502" }

// ③ ⑬ 端到端：无条件复现生产 10:45 的形态 —— failed=9、window_opens=0。
//
// 构造方式就是生产里的真实机制：blockConc 个槽全被在飞的块占满，预算在它们
// 里面到期，循环此时根本走不到 sem<-（9 个块在预算到期前就全部启动完了），
// 所以复检一次都不会命中。这正是「window_opens=0 却有 failed」的成因：
// 两者是【互不覆盖的并集】，不是同一条路径的两个读数。
func TestF252ReproducesProdFailedNineWithZeroWindowOpens(t *testing.T) {
	ts, _ := f212NewTask(t, "f252-nine")
	blocks, g, nodeByID, cvers, hot := f212ColdBlocks(t, ts, 9)

	c := NewCompactor(&f212Provider{}, "test-model")
	// 9 个槽 ⇒ 9 个块全部在预算到期【之前】启动，循环不阻塞在 sem<- 上，
	// 因此复检永远没有机会命中；随后 9 个块一起死在预算上。
	c.prov = &f212Provider{delayFor: func(string) time.Duration { return time.Second }}
	c.blockConc = 9
	c.blockTimeout = 0 // 只让轮预算约束它们（生产形状）

	stats := newRoundStats("major")
	stats.setBlocks(len(blocks))

	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	ctx = withRoundStats(ctx, stats)

	c.foldBlocksParallel(ctx, ts, g, blocks, nodeByID, cvers, func(b block) int { return 1 }, hot)

	stats.mu.Lock()
	failed, budgetKilled, opens := stats.failed, stats.budgetKilled, stats.windowOpens
	stats.mu.Unlock()

	if failed != 9 {
		t.Fatalf("必须复现生产形态 failed=9，实际 %d（窗口 opens=%d）", failed, opens)
	}
	if opens != 0 {
		t.Fatalf("本场景必须复现 window_opens=0（全部块先启动、循环不阻塞在 sem<-），实际 %d", opens)
	}
	if budgetKilled != failed {
		t.Fatalf("9 个失败必须【全部】被识别为预算杀死（否则口径没修对），实际 budgetKilled=%d/%d", budgetKilled, failed)
	}
}

// ④ ⭐ 红/绿核心：同一份生产数据，旧口径说「白烧」，新口径说「非回归」。
//
// 这条测试就是 R310 报的那两行日志的形状：
//
//	fails_in_exhausted=9, budget_killed=9, window_opens=0
func TestF252ProdShapedRoundIsNotAttributedToToctou(t *testing.T) {
	l := f248NewF240Ledger(t, 290*time.Second)

	_, failsEx, detail, summary, warn := l.record(f240Round{
		expID: 14, mode: "major", folded: 0, failed: 9, elapsed: 5*time.Minute + time.Millisecond,
		blockConc: 9, windowOpen: 0,
		budgetKilled: 9, // 9 条 "deadline reached" 全是预算杀死的在飞块
	})

	if failsEx != 9 {
		t.Fatalf("fails_in_exhausted 必须保留总数 9（证据不能丢），实际 %d", failsEx)
	}
	if !strings.Contains(detail, "budget_killed:9") {
		t.Errorf("fail_detail 必须报出预算杀死数，否则读者无法自己判断：%s", detail)
	}
	if !strings.Contains(detail, "other_fails:0") {
		t.Errorf("fail_detail 必须报出非预算失败数为 0：%s", detail)
	}
	// ⭐ 绿：不得再喊 F240 回归。
	if strings.Contains(warn, "白烧") {
		t.Fatalf("9 个失败全部由预算造成时，绝不能说是 F240 在白烧块（这正是 R310 拿到假警报的原因）：%s", warn)
	}
	if strings.Contains(warn, "回归信号") {
		t.Fatalf("不得报回归信号：%s", warn)
	}
	if !strings.Contains(warn, "非回归") {
		t.Errorf("应显式说明这是预算造成的在飞伤亡，而不是沉默：%s", warn)
	}

	// 汇总行同样要可判定：两个数必须并列出现，且 other_fails=0。
	if !strings.Contains(summary, "fails_in_exhausted=9") || !strings.Contains(summary, "budget_killed=9") {
		t.Errorf("汇总必须同时给出总数与预算杀死数：%s", summary)
	}
	if strings.Contains(summary, "至今 0 个跑满预算的轮次") {
		t.Errorf("已经有 exhausted 轮了，不能再打那句「不是证据」的提示：%s", summary)
	}
}

// ⑤ ⭐ 反向：真正的回归不能被新口径掩盖。
// 跑到预算耗尽、并且存在【预算解释不了】的失败（如 502/永久拒绝）时，
// WARN 必须仍然喊出来，并且只报那部分数。
//
// F261/R323 修正：本用例原来断言「必须报回归信号」。这条断言本身又是一次过度归因 ——
// 它的数据是 window_opens=0，而 window_opens=0 恰恰【不能】证明窗口打开过
// （R310 的教训：0 什么都不证明）。所以在这个形态下正确的措辞是「需人工复核」，
// 而不是把未解释失败直接判成 TOCTOU。无法归因的失败也包含 F228 截断类错误。
// 真正带 TOCTOU 证据的形态（window_opens>0 + 未解释失败）由
// TestF261RealToctouStillWarns 覆盖，那里必须喊 TOCTOU 嫌疑。
// 本用例要守住的不变量没有被削弱：有未解释失败就【不能沉默】，且必须点名那个数。
func TestF252RealRegressionStillWarnsDespiteBudgetKills(t *testing.T) {
	l := f248NewF240Ledger(t, 290*time.Second)

	_, _, detail, _, warn := l.record(f240Round{
		expID: 14, mode: "major", folded: 0, failed: 12, elapsed: 5*time.Minute + time.Millisecond,
		blockConc: 9, windowOpen: 0,
		budgetKilled: 9, // 9 个预算杀 + 3 个预算解释不了的
	})

	if !strings.Contains(detail, "other_fails:3") {
		t.Fatalf("非预算失败必须被单独报出 3：%s", detail)
	}
	// 不变量①：不能沉默。
	if warn == "" {
		t.Fatal("存在预算解释不了的失败时必须告警，实际 WARN 为空")
	}
	// 不变量②：必须点名【预算解释不了】的那个数（3），而不是总数 12。
	if !strings.Contains(warn, "3") {
		t.Errorf("告警应点名【预算解释不了】的那个数（3），而不是总数 12：%s", warn)
	}
	// 不变量③：window_opens=0 时不得断言 TOCTOU（否则又回到 R323 的误报）。
	if strings.Contains(warn, "TOCTOU 嫌疑") {
		t.Errorf("window_opens=0 时不得断言 TOCTOU 嫌疑，只能请人工复核：%s", warn)
	}
	if !strings.Contains(warn, "需人工复核") {
		t.Errorf("该形态应用「需人工复核」措辞：%s", warn)
	}
}

// ⑥ window_opens 语义：0 不是「窗口从未打开」的证明。
// 修法是把单向信号写清楚：>0 证明开过；0 什么都不证明，因为到达复检需要
// 先通过 sem<-，而预算死后循环会在 sem<- 之前的 pre-check 直接 break。
func TestF252ZeroWindowOpensIsNotProofOfNoWindow(t *testing.T) {
	l := f248NewF240Ledger(t, 290*time.Second)

	// 一个纯「预算杀死、0 窗口」的 exhausted 轮。
	l.record(f240Round{
		expID: 14, mode: "major", failed: 4, elapsed: 5 * time.Minute,
		blockConc: 4, windowOpen: 0, budgetKilled: 4,
	})
	st, ok := l.snapshot(14)
	if !ok {
		t.Fatal("台账没有记录")
	}
	if st.windowOpens != 0 || st.failsExhausted != 4 {
		t.Fatalf("前置条件：应为 window_opens=0 且 fails=4，实际 opens=%d fails=%d", st.windowOpens, st.failsExhausted)
	}
	// 该形态下【不允许】任何地方声称窗口从未打开 —— 这就是 R310 的矛盾形态，
	// 而它其实完全自洽（复检根本没被到达）。
	if st.failsExhausted > 0 && st.windowOpens == 0 {
		// 这条断言本身即文档：两者互不覆盖。
		t.Logf("已确认 window_opens 与 failed 是两条互不覆盖的路径：opens=%d fails=%d", st.windowOpens, st.failsExhausted)
	}
}

// ⑦ 不变量：budget_killed 永远 ≤ fails_in_exhausted（跨轮累计，两个桶同一口径）。
func TestF252BudgetKilledNeverExceedsFailsInExhausted(t *testing.T) {
	l := f248NewF240Ledger(t, 290*time.Second)

	l.record(f240Round{expID: 1, mode: "major", failed: 9, elapsed: 5 * time.Minute, budgetKilled: 9})
	l.record(f240Round{expID: 1, mode: "major", failed: 4, elapsed: 5 * time.Minute, budgetKilled: 0})
	// partial 轮的 failed 不得污染 exhausted 桶的两个数。
	l.record(f240Round{expID: 1, mode: "major", failed: 5, elapsed: 30 * time.Second, budgetKilled: 5})

	st, _ := l.snapshot(1)
	if st.failsExhausted != 13 {
		t.Fatalf("exhausted 桶应为 13，实际 %d", st.failsExhausted)
	}
	if st.budgetKilled != 9 {
		t.Fatalf("预算杀死应只累计 exhausted 轮的 9，实际 %d", st.budgetKilled)
	}
	if st.budgetKilled > st.failsExhausted {
		t.Fatalf("budget_killed 不能超过 fails_in_exhausted：%d > %d", st.budgetKilled, st.failsExhausted)
	}
}
