package agent

import (
	"context"
	"fmt"
	"strings"
	"testing"
	"time"
)

// =============================================================================
// F261 / R323 · other_fails 归因错误（缺陷 1）
//
// F252 修掉了一个归因错误（预算杀死的在飞伤亡被读成 TOCTOU），同时引入了下一个：
//
//	otherFails := st.failsExhausted - st.budgetKilled
//
// budgetKilled 只收「轮次 ctx 已死 + DeadlineExceeded」，于是【其它所有失败】都
// 落进 other_fails，再被那条 WARN 判成「这才是 F240 的 TOCTOU 嫌疑」。生产
// （startup-b25.log）为同一个 exploration 连喊了 8 次，而它自己相邻的日志就能否证：
//
//	13:40:42 [compaction] block timeout exp=14 ... (per-block cap 2m0s)  ← F212 的 2m 上限
//	13:41:13 [compaction] PERMANENT-FAILURE exp=14 ... status 403         ← 上游永久拒绝
//	13:41:24 [compaction][f240][WARN] other_fails=4 —— F240 的 TOCTOU 嫌疑
//
// 这两个都【不可能】是 TOCTOU：
//   - 块超时要求轮次 ctx 当时【还活着】（F212 的整个语义就是跳过这一块、轮次继续）；
//   - 永久拒绝是对请求字节的判决，与 ctx 时序无关。
//
// TOCTOU 的唯一签名是「块在 ctx 已死之后才 START，~0s 死掉」。同一份生产日志
// grep -c "failed after 0s" = 0。
//
// 本文件的红/绿：
//   RED   只要失败不是预算造成的就喊 TOCTOU（生产实测误报 4 次，累计 8 次）
//   GREEN 先归因再判定：只有「存在无法归因的失败」且「窗口确曾打开」才说嫌疑
// =============================================================================

// ① ⭐ 红/绿核心：只有块超时（F212 的 2m 上限），没有 TOCTOU。
//
// 生产形状（startup-b25.log 13:40:42 → 13:41:24）：
//
//	block timeout exp=14 block=[...] (per-block cap 2m0s) ×2
//	fail_detail={... budget_killed:6, other_fails:4 ...}  ← 其中 2 个就是这两条
//	WARN "这才是 F240 的 TOCTOU 嫌疑"                      ← 误报
func TestF261BlockTimeoutIsNotToctou(t *testing.T) {
	stats := newRoundStats("major")

	// F212 的形态：轮次 ctx 活着，只有子 deadline（blockTimeout）到期。
	alive, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	stats.failForAttempt(alive, fmt.Errorf("responses: %w", context.DeadlineExceeded))
	stats.failForAttempt(alive, fmt.Errorf("responses: %w", context.DeadlineExceeded))

	stats.mu.Lock()
	failed, blockTimedOut, budgetKilled, upstream := stats.failed, stats.blockTimedOut, stats.budgetKilled, stats.upstreamRejected
	stats.mu.Unlock()

	if failed != 2 {
		t.Fatalf("failed 必须仍是总数 2（其它消费者语义不变），实际 %d", failed)
	}
	if blockTimedOut != 2 {
		t.Fatalf("轮次 ctx 活着时的 DeadlineExceeded 必须归因为块超时，实际 blockTimedOut=%d", blockTimedOut)
	}
	if budgetKilled != 0 || upstream != 0 {
		t.Fatalf("块超时不得混进其它桶：budgetKilled=%d upstream=%d", budgetKilled, upstream)
	}

	// ⭐ 绿：台账不得把它算成 other_fails，更不得喊 TOCTOU。
	l := f248NewF240Ledger(t, 290*time.Second)
	_, _, detail, _, warn := l.record(f240Round{
		expID: 14, mode: "major", failed: 2, elapsed: 5 * time.Minute,
		blockConc: 3, windowOpen: 2, blockTimedOut: 2,
	})
	if !strings.Contains(detail, "other_fails:0") {
		t.Fatalf("2 个块超时必须全部归因，other_fails 应为 0：%s", detail)
	}
	if !strings.Contains(detail, "block_timeout:2") {
		t.Fatalf("fail_detail 必须点出块超时桶，否则读者无法复核：%s", detail)
	}
	// 红（现状）会命中：这句是生产误报的原话。
	if strings.Contains(warn, "TOCTOU 嫌疑") {
		t.Fatalf("块超时不是 TOCTOU，绝不能报 TOCTOU 嫌疑（这正是 R323 的 4 次误报）：%s", warn)
	}
	if !strings.Contains(warn, "非回归") {
		t.Errorf("全部可归因时应显式说明非回归，而不是沉默：%s", warn)
	}
	if !strings.Contains(warn, "块超时=2") {
		t.Errorf("非回归文案必须点明归因（块超时=2），否则同样无法复核：%s", warn)
	}
}

// ② 只有 PERMANENT-FAILURE（上游永久拒绝，如 403）。
func TestF261UpstreamPermanentRejectionIsNotToctou(t *testing.T) {
	stats := newRoundStats("major")

	// 生产原文：openai: status 403: {... "providerOptions" model routing is not supported}
	perm := fmt.Errorf("openai: status 403: %s", `{"error":{"code":"API_REQUEST_ERROR_CODE","message":"Error 403: client-supplied \"providerOptions\" model routing is not supported"}}`)
	alive, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	stats.failForAttempt(alive, perm)
	stats.failForAttempt(alive, perm)

	stats.mu.Lock()
	failed, upstream, blockTimedOut := stats.failed, stats.upstreamRejected, stats.blockTimedOut
	stats.mu.Unlock()

	if failed != 2 {
		t.Fatalf("failed 必须是总数 2，实际 %d", failed)
	}
	if upstream != 2 {
		t.Fatalf("403 永久拒绝必须归因为 upstreamRejected，实际 %d", upstream)
	}
	if blockTimedOut != 0 {
		t.Fatalf("永久拒绝不得算成块超时：%d", blockTimedOut)
	}

	l := f248NewF240Ledger(t, 290*time.Second)
	_, _, detail, _, warn := l.record(f240Round{
		expID: 14, mode: "major", failed: 2, elapsed: 5 * time.Minute,
		blockConc: 3, windowOpen: 1, upstreamRejected: 2,
	})
	if !strings.Contains(detail, "other_fails:0") || !strings.Contains(detail, "upstream_rejected:2") {
		t.Fatalf("永久拒绝必须自己被点出且不留 other_fails：%s", detail)
	}
	if strings.Contains(warn, "TOCTOU 嫌疑") {
		t.Fatalf("上游永久拒绝不是 TOCTOU，绝不能报 TOCTOU 嫌疑：%s", warn)
	}
	if !strings.Contains(warn, "上游永久拒绝=2") {
		t.Errorf("非回归文案必须点明上游永久拒绝=2：%s", warn)
	}
}

// ③ ⭐ 生产原始形态逐条对齐：13:41:24 那一轮（2 块超时 + 2 永久拒绝 = other_fails 4）。
//
// 这是 R323 报的 4 次误报中第一次的【精确复现】：
//
//	exhausted_rounds=2, fails_in_exhausted=10, budget_killed=6, other_fails=4, window_opens=2
//
// 红（旧口径）：other_fails=4 > 0 ⇒ "这才是 F240 的 TOCTOU 嫌疑"
// 绿（新口径）：4 = 2 块超时 + 2 永久拒绝，未解释 0 ⇒ 非回归
func TestF261ProdRound134124IsFullyAttributed(t *testing.T) {
	l := f248NewF240Ledger(t, 290*time.Second)

	// 第 1 轮（13:31:23）：3 个预算杀死，0 其它。
	l.record(f240Round{expID: 14, mode: "major", failed: 3, elapsed: 5 * time.Minute, blockConc: 3, windowOpen: 1, budgetKilled: 3})
	// 第 2 轮（13:41:24）：7 个失败 = 3 预算杀死 + 2 块超时 + 2 永久拒绝。
	_, _, detail, _, warn := l.record(f240Round{
		expID: 14, mode: "major", failed: 7, elapsed: 5*time.Minute + 4*time.Second,
		blockConc: 3, windowOpen: 1,
		budgetKilled: 3, blockTimedOut: 2, upstreamRejected: 2,
	})

	for _, want := range []string{"fails_in_exhausted:10", "budget_killed:6", "block_timeout:2", "upstream_rejected:2", "other_fails:0"} {
		if !strings.Contains(detail, want) {
			t.Fatalf("生产 13:41:24 的数值必须逐项复现（缺 %s）：%s", want, detail)
		}
	}
	if strings.Contains(warn, "TOCTOU 嫌疑") {
		t.Fatalf("生产这一轮 4 个 other_fails 全部是块超时+永久拒绝，误报必须消失：%s", warn)
	}
	if !strings.Contains(warn, "非回归") {
		t.Fatalf("应改为明确归因的非回归说明：%s", warn)
	}
}

// ④ 真有 TOCTOU（window_opens>0 且有无法归因的失败）⇒ 红/绿都必须 WARN。
// 修法不能让真回归沉默。
func TestF261RealToctouStillWarns(t *testing.T) {
	l := f248NewF240Ledger(t, 290*time.Second)
	_, _, detail, _, warn := l.record(f240Round{
		expID: 14, mode: "major", failed: 5, elapsed: 5 * time.Minute,
		blockConc: 3, windowOpen: 1,
		budgetKilled: 3, blockTimedOut: 1, upstreamRejected: 0, // 3+1=4 → 剩 1 个未解释
	})
	if !strings.Contains(detail, "other_fails:1") {
		t.Fatalf("未解释失败必须被单独报出 1：%s", detail)
	}
	if warn == "" || !strings.Contains(warn, "TOCTOU 嫌疑") {
		t.Fatalf("窗口打开且有未解释失败时必须仍报 TOCTOU 嫌疑，实际 WARN=%q", warn)
	}
	if !strings.Contains(warn, "未解释 1") {
		t.Errorf("嫌疑文案必须点名未解释的那个数（1），而不是总数 5：%s", warn)
	}
}

// ⑤ 有未解释失败但窗口没开 ⇒ 说「需人工复核」，不得断言 TOCTOU。
// R310 的教训：window_opens=0 不能证明窗口没开，但更不能证明它开过。
func TestF261UnexplainedWithoutWindowNeedsHumanNotToctou(t *testing.T) {
	l := f248NewF240Ledger(t, 290*time.Second)
	_, _, _, _, warn := l.record(f240Round{
		expID: 14, mode: "major", failed: 2, elapsed: 5 * time.Minute,
		blockConc: 3, windowOpen: 0, budgetKilled: 0,
	})
	if warn == "" {
		t.Fatal("有未解释失败时不能沉默")
	}
	if strings.Contains(warn, "TOCTOU 嫌疑") {
		t.Fatalf("window_opens=0 时不得断言 TOCTOU 嫌疑，只能请人工复核：%s", warn)
	}
	if !strings.Contains(warn, "需人工复核") {
		t.Fatalf("应明确要求人工复核：%s", warn)
	}
}

// ⑥ 分类器不变量：三个已知桶之和 ≤ failed，且桶之间互斥。
//
// 注意 403 的正文是【必须】带语义证据的：F201/F202 把裸 403 判为 Unknown（不永久），
// 只有正文写出「人修才会变」的事实时才永久。所以这里用生产原文，而不是裸 "status 403"。
func TestF261BucketsAreDisjointAndBounded(t *testing.T) {
	stats := newRoundStats("major")
	dead, cancelDead := context.WithCancel(context.Background())
	cancelDead()
	alive, cancelAlive := context.WithTimeout(context.Background(), time.Minute)
	defer cancelAlive()

	// 生产原文（startup-b25.log 13:41:13）——正文含 "model routing is not supported"
	// ⇒ ForbiddenPermanent ⇒ IsPermanentRequestError = true。
	perm := fmt.Errorf(`openai: status 403: {"error":{"code":"API_REQUEST_ERROR_CODE","message":"Error 403: client-supplied \"providerOptions\" model routing is not supported"}}`)

	stats.failForAttempt(dead, context.DeadlineExceeded)                      // 预算杀死
	stats.failForAttempt(alive, context.DeadlineExceeded)                     // 块超时
	stats.failForAttempt(alive, perm)                                         // 上游永久拒绝
	stats.failForAttempt(dead, perm)                                          // ctx 死但仍是上游判决
	stats.failForAttempt(alive, fmt.Errorf("compress: %w", errNotDeadline{})) // 未分类（502 瞬时）

	stats.mu.Lock()
	failed, b, bt, up := stats.failed, stats.budgetKilled, stats.blockTimedOut, stats.upstreamRejected
	stats.mu.Unlock()

	if failed != 5 {
		t.Fatalf("failed 必须是总数 5，实际 %d", failed)
	}
	if b != 1 || bt != 1 || up != 2 {
		t.Fatalf("归因应为 预算1/块超时1/上游2，实际 %d/%d/%d", b, bt, up)
	}
	if b+bt+up > failed {
		t.Fatalf("三个已知桶之和不得大于总数：%d > %d", b+bt+up, failed)
	}
	// 未分类的 1 个必须留在残余里（而不是被塞进任何已知桶）。
	if failed-(b+bt+up) != 1 {
		t.Fatalf("未分类失败应为 1，实际 %d", failed-(b+bt+up))
	}
}
