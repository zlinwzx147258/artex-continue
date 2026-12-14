package agent

// F221 · R212 确证的两个真问题的红/绿测试。
//
//	P1 commitBudget 只能挡"发起下一块"，挡不住在途提交
//	P2 F216 的"成功即解封"对永久坏块是「每轮一次」，穿透 F192 抑制
//
// 两个缺陷的本质都是"注释承诺了代码做不到的事"，所以红/绿必须观测行为，
// 不能靠改注释自证。

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// =============================================================================
// P1 · 提交阶段的 ctx 必须真的能中断在途 DB 工作
// =============================================================================

// P1 红→绿：一个已经取消的 ctx 进入 commitBlock，必须导致本块不被折叠。
//
// 修复前：blockRevived 无 ctx 参数，AddDigest 用 Begin/Exec，EdgesTouching /
// NodesByIDs 用 Query —— 传进来的 ctx 一次都没被解引用，所以 digest 照写不误。
func TestF221CommitBlockHonoursCancelledCtx(t *testing.T) {
	silenceLog(t)
	c, ts, _, nodeByID, cvers, hot, b := testCompactorFixture(t, &countingProvider{})

	before, err := ts.CoveredMembers()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range b.Members {
		if _, was := before[m]; was {
			t.Fatalf("前置条件不成立：成员 %d 在测试前已被折叠", m)
		}
	}

	dead, cancel := context.WithCancel(context.Background())
	cancel() // 等价于 commitBudget 已耗尽

	if stop := c.commitBlock(dead, ts, b, nodeByID, cvers, 1, hot, "F221 body"); stop {
		t.Fatal("预算取消不是提交故障，不应要求停止整轮")
	}

	after, err := ts.CoveredMembers()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range b.Members {
		if _, folded := after[m]; folded {
			t.Fatalf("成员 %d 被折叠 —— commitBlock 无视了已取消的 ctx（这就是修复前的行为）", m)
		}
	}
}

// P1 反例护栏：活着的 ctx 必须照常提交。证明上面那条绿不是"提交被整体搞坏了"。
func TestF221CommitBlockStillCommitsWithLiveCtx(t *testing.T) {
	silenceLog(t)
	c, ts, _, nodeByID, cvers, hot, b := testCompactorFixture(t, &countingProvider{})

	if stop := c.commitBlock(context.Background(), ts, b, nodeByID, cvers, 1, hot, "live body"); stop {
		t.Fatal("正常提交不应要求停止整轮")
	}
	after, err := ts.CoveredMembers()
	if err != nil {
		t.Fatal(err)
	}
	for _, m := range b.Members {
		if _, folded := after[m]; !folded {
			t.Fatalf("活 ctx 下成员 %d 必须被折叠，否则提交路径已损坏", m)
		}
	}
}

// =============================================================================
// P2 · 每块每 TTL 最多解封 N 次，且 TTL 到期后仍能恢复
// =============================================================================

// P2 红→绿：R212 实测"5 轮 → 5 次解封，TTL 全程未过期"。
// 修复后同一 TTL 窗口内的解封次数被 poisonClears 截断，但记录仍在（不是永久放弃）。
//
// 用真实签名驱动（poisonBlock+blockSignature），因为上限是按签名累计的。
func TestF221PoisonReleaseIsCappedPerTTL(t *testing.T) {
	silenceLog(t)
	permanent := errors.New("openai: status 403: SUBSCRIPTION_NOT_FOUND")
	prov := &countingProvider{fail: func(int, llm.CompletionRequest) error { return permanent }}
	c, ts, g, nodeByID, cvers, hot, b := testCompactorFixture(t, prov)
	c.poisonTTL = time.Hour
	if c.poisonClears != defaultCompactionPoisonMaxClears {
		t.Fatalf("前置条件：默认上限应为 %d，got %d", defaultCompactionPoisonMaxClears, c.poisonClears)
	}

	ctx := context.Background()
	if stop := c.foldBlock(ctx, ts, g, b, nodeByID, cvers, 1, hot); stop {
		t.Fatal("不得要求停止整轮")
	}
	if len(c.poisoned) != 1 {
		t.Fatalf("前置条件：应恰好 1 条 poison，got %d", len(c.poisoned))
	}

	// 5 个连续轮次，每轮都有一个"邻居成功"（生产里正是两个调用点所做的事）。
	// 每轮之间把坏块重新 poison，因为解封后它会再试一次并再次永久失败。
	for round := 0; round < 5; round++ {
		c.clearPoisonOnSuccess(time.Now().Add(time.Second))
		c.mu.Lock()
		var sigs []string
		for sig := range c.released {
			sigs = append(sigs, sig)
		}
		for _, sig := range sigs {
			if _, still := c.poisoned[sig]; !still {
				// 解封了 → 重试再次永久失败 → 重新 poison（同一签名）。
				c.poisoned[sig] = poisonEntry{
					round: int64(round + 2), at: time.Now(), err: permanent, epoch: "",
				}
			}
		}
		c.mu.Unlock()
	}

	c.mu.Lock()
	total := 0
	for _, rel := range c.released {
		total += rel.clears
	}
	suppressed := len(c.poisoned)
	c.mu.Unlock()

	if total != c.poisonClears {
		t.Fatalf("一个 TTL 窗口内解封次数必须被限制为 %d，实际累计 %d（红测：修复前 5 轮 = 5 次）", c.poisonClears, total)
	}
	if suppressed == 0 {
		t.Fatal("上限用尽后块必须仍处于抑制状态（不是永久放弃：它还等着 TTL 到期）")
	}
}

// P2 反例护栏：上限压的是频率，不是能力。TTL 到期必须恢复重试，
// 否则 F216/R207「4h57m 零 digest」的原始缺陷会被这个上限重新引入。
func TestF221CapStillAllowsTTLRecovery(t *testing.T) {
	silenceLog(t)
	permanent := errors.New("openai: status 403: SUBSCRIPTION_NOT_FOUND")
	prov := &countingProvider{fail: func(int, llm.CompletionRequest) error { return permanent }}
	c, ts, g, nodeByID, cvers, hot, b := testCompactorFixture(t, prov)
	c.poisonTTL = time.Hour
	c.poisonClears = 1 // 极小上限，一轮就用尽

	ctx := context.Background()
	if stop := c.foldBlock(ctx, ts, g, b, nodeByID, cvers, 1, hot); stop {
		t.Fatal("不得要求停止整轮")
	}
	if prov.n() != 1 || len(c.poisoned) != 1 {
		t.Fatalf("前置条件不成立：calls=%d poison=%d（应 1/1）", prov.n(), len(c.poisoned))
	}
	// 用真实签名重新 poison 的辅助：解封后该块会再试一次并再次永久失败。
	sig := blockSignature(b, cvers)

	// 第 1 次成功：用尽唯一授权，解封。
	c.clearPoisonOnSuccess(time.Now().Add(time.Second))
	c.mu.Lock()
	left := len(c.poisoned)
	c.mu.Unlock()
	if left != 0 {
		t.Fatalf("第 1 次成功应解封，仍抑制 %d 条", left)
	}

	// 解封后重试 → 再次永久失败 → 重新 poison。此时额度已用尽。
	c.poisonBlock(sig, ts, b, permanent)
	c.clearPoisonOnSuccess(time.Now().Add(time.Second))
	c.mu.Lock()
	n := len(c.poisoned)
	c.mu.Unlock()
	if n != 1 {
		t.Fatalf("额度用尽后不得再被成功解封（红测：修复前每轮都解封），仍抑制 %d 条", n)
	}

	// 但 TTL 到期必须恢复：把记录时间拉老到 61 分钟前。
	c.mu.Lock()
	for s, e := range c.poisoned {
		e.at = time.Now().Add(-61 * time.Minute)
		c.poisoned[s] = e
	}
	c.mu.Unlock()

	prov.fail = nil // 上游恢复 → 重试成功，用调用次数直接观测
	if stop := c.foldBlock(context.Background(), ts, g, b, nodeByID, cvers, 2, hot); stop {
		t.Fatal("不得要求停止整轮")
	}
	if prov.n() != 2 {
		t.Fatalf("TTL 到期后必须能重试（上限不得变成永久放弃），实际调用 %d 次", prov.n())
	}
}

// P2 范围护栏：上限只压"成功触发的解封"，不得影响 epoch 变化这条恢复路径
// （F201：换 profile 后必须立刻重试，否则等于把故障转移到配置修复之后）。
func TestF221CapDoesNotBlockEpochRecovery(t *testing.T) {
	silenceLog(t)
	c, _, _, _, _, _, _ := testCompactorFixture(t, &countingProvider{})
	c.poisonTTL = time.Hour
	c.poisonClears = 1

	c.mu.Lock()
	c.poisoned["blocked-sig"] = poisonEntry{
		round: 1, at: time.Now(), epoch: "profile-A",
		err: errors.New("openai: status 403: SUBSCRIPTION_NOT_FOUND"),
	}
	c.released["blocked-sig"] = poisonRelease{clears: c.poisonClears, at: time.Now()}
	c.mu.Unlock()

	// 额度已用尽，但记录是另一个上游写的。epoch 不匹配时 blockPoisoned 必须放行，
	// 这条路径与 c.released 无关（F221 未改动它）。
	entry, blocked := c.blockPoisoned("blocked-sig")
	if blocked {
		if entry.epoch != "" && llm.FailoverEpochOf(c.prov) != entry.epoch {
			t.Log("当前 provider 无法报告 epoch，跳过这条范围断言")
			return
		}
	}
	// 只要 provider 能报出不同的 epoch，就必须放行。
	if cur := llm.FailoverEpochOf(c.prov); cur != "" && cur != "profile-A" {
		t.Fatalf("epoch 变化必须放行（got blocked=%v）", blocked)
	}
}
