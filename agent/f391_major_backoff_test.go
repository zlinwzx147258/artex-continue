package agent

import (
	"testing"
	"time"
)

// F391 · major 的触发条件是**单调**的，必须能退避，否则永久空转。
//
// 触发：`needMajor := activeDigests >= c.m`（c.m = 8）。一个任务一旦积累到 8 个以上
// digest，这个条件**永远不会**变回 false。于是每次 planner 唤醒都会启动一个 major，
// 它重新推导出**完全相同**的分组、发现每个签名都已存在、什么都不提交。
//
// 生产实测（task 14，2026-11-23 01:49–02:27，连续七轮）：
//
//	folded=0  attempted=569  failed=0  elapsed=74–114ms  uncompressed=245
//
// 每 10 分钟烧 74ms 做一次图加载 + 分组 + 签名计算，只为得出同一个结论。
//
// 关键区分：这**不是**失败（failed=0），也**不是** deferred（没有「留给下一轮」的活）。
// 那 245 个未压缩节点是冷单例 —— 既没有 cold 兄弟，也没有共享父节点 —— 重跑同一轮
// 分组在原理上不可能改变它。这是 GROUPING 问题，不是重试能解决的。
func TestF391MajorBackoffArmsAndExpires(t *testing.T) {
	c := NewCompactor(nil, "test")
	const exp int64 = 14

	// 一开始没有退避。
	if c.majorBackedOff(exp) {
		t.Fatal("初始状态不应退避")
	}

	// 记录一次 no-op。
	c.noteMajorNoop(exp)
	if !c.majorBackedOff(exp) {
		t.Fatal("no-op 之后应退避")
	}

	// 退避只影响这个探索，不影响别的。
	if c.majorBackedOff(99) {
		t.Fatal("退避不应泄漏到其它探索")
	}
}

// 退避窗口必须**自清除**：一个窗口过去后必须重新允许 major。
//
// 如果写成一个永久闩锁（"曾经 no-op 过就再也不压"），新的冷簇将永远得不到压缩 ——
// 那是比空转更糟的缺陷。
func TestF391MajorBackoffExpires(t *testing.T) {
	c := NewCompactor(nil, "test")
	const exp int64 = 15

	c.noteMajorNoop(exp)
	// 手动把截止时间推到过去，模拟窗口结束（不 sleep 10 分钟）。
	c.mu.Lock()
	c.noopUntil[exp] = time.Now().Add(-time.Second)
	c.mu.Unlock()

	if c.majorBackedOff(exp) {
		t.Fatal("窗口已过，不应再退避")
	}
	// R392 P2-2 · 读取**不**清除过期条目。
	//
	// 早先的实现边读边删（"窗口过了，再试一次"），但调用它的 OnPlannerRound 只是
	// **决定**允许 major，之后还要过 tryStart —— 那里仍可能拒绝（60s cooldown、
	// 或已有轮次在跑）。条目在那时已经没了，于是下一次唤醒又要付全额重推导，
	// 而中间根本没跑过 major。
	//
	// 过期条目改由**写路径**回收（noteMajorNoop 覆盖、clearMajorNoop 删除），
	// 且 map 的键空间与 running/lastRun 相同（按探索），留一个过期时间戳不会长胖。
	c.mu.Lock()
	_, still := c.noopUntil[exp]
	c.mu.Unlock()
	if !still {
		t.Fatal("读取不应删除条目（那会提前消耗退避额度）")
	}
}

// 真正产出工作的轮次必须**立即清除**退避，不能等窗口自然过期。
//
// 否则：图变了 → major 真的折了块 → 但退避还在 → 下一次变更要等到窗口结束才被处理。
func TestF391ClearBackoffOnRealWork(t *testing.T) {
	c := NewCompactor(nil, "test")
	const exp int64 = 16

	c.noteMajorNoop(exp)
	if !c.majorBackedOff(exp) {
		t.Fatal("前置：应处于退避态")
	}

	c.clearMajorNoop(exp)
	if c.majorBackedOff(exp) {
		t.Fatal("真实工作之后应立即解除退避")
	}
}

// roundStats.Noop 的语义：只有**确实**什么都没做才为 true。
func TestF391NoopFlagSemantics(t *testing.T) {
	// nil 安全（logRound 里的 r == nil 分支）
	var nilStats *roundStats
	if nilStats.Noop() {
		t.Fatal("nil stats 不应报告 noop")
	}

	// 默认（零值）不是 no-op —— 一个什么字段都没设的 stats 不能声称「我这轮没事做」。
	fresh := newRoundStats("major")
	if fresh.Noop() {
		t.Fatal("新建的 stats 默认不应是 noop")
	}

	fresh.setNoop()
	if !fresh.Noop() {
		t.Fatal("setNoop 之后应报告 noop")
	}
}

// 并发安全：noteMajorNoop / majorBackedOff 会被多个 planner 轮次并发调用。
// 没有 -race 时（CGO_ENABLED=0）用一次简单的并发压测兜底。
func TestF391BackoffConcurrentSafe(t *testing.T) {
	c := NewCompactor(nil, "test")
	done := make(chan struct{})
	for i := 0; i < 8; i++ {
		go func(n int64) {
			defer func() { done <- struct{}{} }()
			for j := 0; j < 100; j++ {
				c.noteMajorNoop(n)
				_ = c.majorBackedOff(n)
				c.clearMajorNoop(n)
			}
		}(int64(i))
	}
	for i := 0; i < 8; i++ {
		<-done
	}
}
