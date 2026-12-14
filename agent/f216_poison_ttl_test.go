package agent

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// =============================================================================
// F216 · R207 P0：毒化块永不复原。
//
// R207 实测（B18，7h22m 窗口）：15:56 上游 403 SUBSCRIPTION_NOT_FOUND 把 41 个
// block 逐个 poison；上游 20:07 恢复（ok 回到 3-4 次/分），但 20:17:50 仍在 skip
// 同一批块（"failed permanently ... 3h51m22s ago"），digest 零产出 4h57m。
//
// 代码并没有 bug —— 它精确执行了「6h TTL」。问题在于 TTL 选得比故障窗口还长，
// 于是"保护"变成了"事实性永久放弃"。修复分两半，这里各测一半：
//
//	① TTL 到期必须重试（兜底，覆盖"整体冻结、无任何成功可观测"的情形）
//	② 任何一次成功必须立刻清空（快速恢复，不必等 TTL）
//	③ 二者都不得破坏 F192/F201：TTL 内、同上游、刚 poison 的块仍必须被抑制。
// =============================================================================

// poisonOneBlock 用一次永久 400 把 fixture 的 block 打进 poison 表，并断言确实
// 只调用了 1 次（即首轮 poison 生效）。返回可复用的 compactor 与"再来一轮"闭包。
func poisonOneBlock(t *testing.T) (*Compactor, *countingProvider, func(round int) bool) {
	t.Helper()
	permanent := errors.New("openai: status 400: unsupported_parameter: temperature")
	prov := &countingProvider{fail: func(int, llm.CompletionRequest) error { return permanent }}
	c, ts, g, nodeByID, cvers, hot, b := testCompactorFixture(t, prov)
	ctx := context.Background()
	if stop := c.foldBlock(ctx, ts, g, b, nodeByID, cvers, 1, hot); stop {
		t.Fatal("不得要求停止整轮")
	}
	if prov.n() != 1 {
		t.Fatalf("首轮应恰好 1 次调用（进入 poison），got %d", prov.n())
	}
	again := func(round int) bool { return c.foldBlock(ctx, ts, g, b, nodeByID, cvers, round, hot) }
	return c, prov, again
}

// ③ 回归护栏：TTL 内、同上游的刚 poison 块必须继续被抑制，否则 F192 辛苦修掉的
// "同一请求 321 次重发"会立刻回归。这是本文件里唯一一个"修复前后都应通过"的用例 ——
// 它证明后两个红测的失败是因为 TTL/清空没生效，而不是因为 poison 根本没写进去。
func TestF216FreshPoisonStillSuppressedWithinTTL(t *testing.T) {
	silenceLog(t)
	c, prov, foldAgain := poisonOneBlock(t)
	c.poisonTTL = time.Hour // 显式固定，避免依赖默认值
	for round := 2; round <= 4; round++ {
		if stop := foldAgain(round); stop {
			t.Fatalf("第 %d 轮不得停止整轮", round)
		}
	}
	if prov.n() != 1 {
		t.Fatalf("TTL 内必须保持抑制（F192 意图）：应恒为 1 次，实际 %d", prov.n())
	}
}

// ① TTL 红/绿：把 poison 的时间戳倒拨到 TTL 之外，块必须被重新尝试。
//
// 真变异：修复前 TTL 是写死的 6h 常量，无法被测试压缩时间，只能靠真实等待 6 小时 ——
// 所以旧实现下本用例根本无法表达。现在 TTL 是字段，可以倒拨时间戳。
func TestF216ExpiredPoisonIsRetried(t *testing.T) {
	silenceLog(t)
	c, prov, foldAgain := poisonOneBlock(t)
	c.poisonTTL = time.Hour

	c.mu.Lock()
	for sig, e := range c.poisoned {
		e.at = time.Now().Add(-61 * time.Minute) // 距那次失败 1h1m
		c.poisoned[sig] = e
	}
	c.mu.Unlock()

	prov.fail = nil // 上游恢复 → "是否重试"可由调用次数直接观测
	if stop := foldAgain(2); stop {
		t.Fatal("不得要求停止整轮")
	}
	if prov.n() != 2 {
		t.Fatalf("TTL 过期后必须重试一次（红测：过期仍 skip 时此处为 1），实际 %d 次", prov.n())
	}
}

// ①反例护栏：TTL 尚未过期时不得重试，证明上面的绿不是"TTL 被永久忽略"。
func TestF216UnexpiredPoisonIsNotRetried(t *testing.T) {
	silenceLog(t)
	c, prov, foldAgain := poisonOneBlock(t)
	c.poisonTTL = time.Hour

	c.mu.Lock()
	for sig, e := range c.poisoned {
		e.at = time.Now().Add(-59 * time.Minute) // 仍在 TTL 内
		c.poisoned[sig] = e
	}
	c.mu.Unlock()

	prov.fail = nil
	if stop := foldAgain(2); stop {
		t.Fatal("不得要求停止整轮")
	}
	if prov.n() != 1 {
		t.Fatalf("TTL 未过期时必须保持抑制，实际 %d 次", prov.n())
	}
}

// ② 成功即清空（单元）：注入一条 poison，然后调用清理入口，必须被清空。
func TestF216SuccessClearsPoison(t *testing.T) {
	logs := silenceLog(t)
	c, _, _ := poisonOneBlock(t)
	if len(c.poisoned) != 1 {
		t.Fatalf("前置条件：应有 1 条 poison，got %d", len(c.poisoned))
	}
	c.clearPoisonOnSuccess(time.Now().Add(time.Second))
	if len(c.poisoned) != 0 {
		t.Fatalf("成功之后 poison 必须被清空，仍有 %d 条", len(c.poisoned))
	}
	if !strings.Contains(logs.String(), "upstream recovered") {
		t.Error("清空必须留下可 grep 的恢复日志")
	}
}

// ② 成功即清空（端到端接线）：不手动调用清理函数，而是让**真实的 foldBlock 成功一次**，
// 验证接线正确 —— 否则"函数写好了但没人调用"会假绿通过。
//
// 关键：被 poison 的块自己不会发请求（这正是 R207 生产现场的困境 —— 41 个块全
// poison，compactor 0 次调用，"成功即清空"永远没有触发者）。所以用一个**签名不同**
// 但成员相同的块来触发成功：members 不变、content_version 变化 → signature 不同 →
// 不被 poison 挡住 → 真的发出请求并成功。
func TestF216SuccessPathIsWiredToClearPoison(t *testing.T) {
	silenceLog(t)
	permanent := errors.New("openai: status 403: SUBSCRIPTION_NOT_FOUND")
	prov := &countingProvider{fail: func(int, llm.CompletionRequest) error { return permanent }}
	c, ts, g, nodeByID, cvers, hot, b := testCompactorFixture(t, prov)
	ctx := context.Background()

	// 第 1 轮：永久 403 → poison。
	if stop := c.foldBlock(ctx, ts, g, b, nodeByID, cvers, 1, hot); stop {
		t.Fatal("不得要求停止整轮")
	}
	if prov.n() != 1 || len(c.poisoned) != 1 {
		t.Fatalf("前置条件不成立：calls=%d poison=%d（应 1/1）", prov.n(), len(c.poisoned))
	}

	// 上游恢复，且让这个块拥有一个新签名（模拟内容版本变化 → 是新请求）。
	prov.fail = nil
	cvers2 := map[int64]int{}
	for k, v := range cvers {
		cvers2[k] = v
	}
	for _, m := range b.Members {
		cvers2[m]++ // 成员内容版本变化 → blockSignature 不同
	}
	if blockSignature(b, cvers2) == blockSignature(b, cvers) {
		t.Fatal("前置条件：签名必须变化，否则本用例退化成 TTL 用例")
	}

	if stop := c.foldBlock(ctx, ts, g, b, nodeByID, cvers2, 2, hot); stop {
		t.Fatal("不得要求停止整轮")
	}
	if prov.n() != 2 {
		t.Fatalf("新签名应发出第 2 次调用，实际 %d 次", prov.n())
	}
	// 成功路径必须在 commit 之前清空：即使 commit 因 fixture 原因失败，poison 也已清。
	if len(c.poisoned) != 0 {
		t.Fatalf("成功路径必须触发清空（接线缺失时此处仍有 %d 条）", len(c.poisoned))
	}
}

// ② 范围界定：清空只针对**同一上游**。epoch 不同时，那次成功不能证明另一个上游
// 也恢复了（F201 的论证反向应用）。
func TestF216SuccessDoesNotClearOtherUpstreamPoison(t *testing.T) {
	silenceLog(t)
	permanent := errors.New("openai: status 400: unsupported_parameter: temperature")
	inner := &countingProvider{fail: func(int, llm.CompletionRequest) error { return permanent }}
	prov := &epochProvider{countingProvider: inner, epoch: "chain:4:rev1"}
	c, ts, g, nodeByID, cvers, hot, b := testCompactorFixture(t, prov)
	c.prov = prov
	ctx := context.Background()

	if stop := c.foldBlock(ctx, ts, g, b, nodeByID, cvers, 1, hot); stop {
		t.Fatal("不得要求停止整轮")
	}
	if len(c.poisoned) != 1 {
		t.Fatalf("应记录 1 条 poison，got %d", len(c.poisoned))
	}

	// 换上游后发生一次成功：旧上游的 poison 必须保留。
	prov.epoch = "chain:9:rev2"
	c.clearPoisonOnSuccess(time.Now().Add(time.Second))
	if len(c.poisoned) != 1 {
		t.Fatalf("换上游后的成功不得清除原上游的 poison（应保留 1 条，实际 %d）", len(c.poisoned))
	}

	// 回到原上游后成功：这次必须清空。
	prov.epoch = "chain:4:rev1"
	c.clearPoisonOnSuccess(time.Now().Add(time.Second))
	if len(c.poisoned) != 0 {
		t.Fatalf("同一上游成功后必须清空，仍有 %d 条", len(c.poisoned))
	}
}
// ② 时间界护栏：**本次尝试开始之后**才写入的 poison 不得被本次成功清掉。
//
// 这是并行路径（blockConc>1）的真实竞争：同一批里 block A 永久失败、block B 成功。
// 若 B 的成功把 A 刚写入的记录一并清掉，A 就会**每一轮**都被重发一次 —— 只要还有
// 邻居在成功，就永远如此，正是 F192 花力气修掉的"同一请求反复重发"以另一种形式
// 回归（从 60s 一次变成每轮一次，且永不停歇）。
//
// 因此清空必须按"尝试开始时已存在的记录"界定，而不是"清整个 map"。
func TestF216SuccessDoesNotClearRecordsStampedDuringAttempt(t *testing.T) {
	silenceLog(t)
	c, _, _ := poisonOneBlock(t) // 既有记录
	c.mu.Lock()
	existingAt := time.Now()
	// 再注入一条"本次尝试期间才失败"的记录（时间戳晚于 attemptStart）。
	attemptStart := existingAt
	c.poisoned["stamped-during-attempt"] = poisonEntry{
		round: 2, at: existingAt.Add(time.Second), err: errors.New("openai: status 403: SUBSCRIPTION_NOT_FOUND"),
	}
	c.mu.Unlock()
	if len(c.poisoned) != 2 {
		t.Fatalf("前置条件：应 2 条，got %d", len(c.poisoned))
	}

	c.clearPoisonOnSuccess(attemptStart)

	if _, still := c.poisoned["stamped-during-attempt"]; !still {
		t.Fatal("本次尝试期间写入的 poison 不得被本次成功清除（否则并行路径会每轮重发同一块）")
	}
	if len(c.poisoned) != 1 {
		t.Fatalf("只应清除尝试开始前存在的记录（应为 1 条，实际 %d）", len(c.poisoned))
	}
}
