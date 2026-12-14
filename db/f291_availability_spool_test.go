package db

// F291 · 红/绿（db 层）：spool 接管必须把失败喂给 availability 状态机。
//
// 缺陷机制（R357 实测 448 行 / 59 次误判恢复）：
//
//	db/exploration.go 的 AppendActivity 在 spool 接管后返回 (0, nil)
//	→ server/engine.go 把 nil 读成「PG 恢复」→ NotePGSuccess() 清零 down/fails
//	→ 下一次失败又从 1s 起步 ⇒ 退避永远升不到 30s 上限。
//
// 本文件钉住 db 层的两半契约：
//  ① 接管时返回 deferred≠nil（原始连接错误），err==nil，id==0；
//  ② 接管时状态机必须是 down（而不是被清零）—— 这是引擎侧无法自救的那一半，
//     因为 spool 之后 err 已经不存在了，engine 根本看不到任何错误。
//
// 特别是 ②：候选方案 D（在 engine 里查 AvailabilitySnapshot 再决定是否
// NotePGSuccess）在本缺陷上是不充分的 —— 它只能阻止「误清零」，却没有任何人
// 把这次失败计入状态机，于是 fails 永远停在首次迁移的那一次，退避窗口同样
// 升不到 30s。所以失败必须在 db 层就地 NotePGError。

import (
	"testing"
	"time"
)

// TestF291SpooledAppendFeedsAvailabilityGuard is the db-layer green.
func TestF291SpooledAppendFeedsAvailabilityGuard(t *testing.T) {
	// ORDER IS LOAD-BEARING: f275DeadDB -> openDeadHandle calls
	// isolatePGAvailability, which SWAPS IN its own fresh guard. Installing ours
	// first would be silently discarded, the assertions below would then inspect a
	// guard nobody writes to, and the test would fail for a reason that has nothing
	// to do with the fix. Build the handle first, install the guard second.
	d := f275DeadDB(t, t.TempDir())

	clock := time.Unix(1700000000, 0)
	guard := NewAvailabilityForTest(func() time.Time { return clock }, func(string, ...any) {})
	prev := SetPGAvailabilityForTest(guard)
	t.Cleanup(func() { SetPGAvailabilityForTest(prev) })

	store := d.Exploration(1)

	// 12 spooled writes over a simulated 90s outage.
	for i := 0; i < 12; i++ {
		clock = clock.Add(5 * time.Second)
		if _, err := store.AppendActivity(Activity{Worker: "worker", Kind: "tool_use", Tool: "bash"}); err != nil {
			t.Fatalf("第 %d 条：spool 接管时应返回 nil，得到 %v", i, err)
		}
	}

	snap := guard.Snapshot()
	if !snap.Down {
		t.Fatalf("红/绿：spool 接管后状态机应为 down，得到 down=%v fails=%d "+
			"（红=被当成恢复清零）", snap.Down, snap.Fails)
	}
	if snap.Fails < 12 {
		t.Fatalf("红/绿：12 次失败应全部计入，得到 fails=%d（红=只记首次/被清零）", snap.Fails)
	}
	if snap.NextProbeIn < 20*time.Second {
		t.Fatalf("红/绿：退避窗口应升到接近 30s，得到 %v（红=停在 1s）", snap.NextProbeIn)
	}
	t.Logf("绿：12 次 spool 接管 → down=%v fails=%d 退避=%v",
		snap.Down, snap.Fails, snap.NextProbeIn.Round(time.Second))
}

// TestF291GenuineWriteStillReportsSuccess pins the other direction at the db layer:
// a real insert must NOT report a deferral (deferred==nil), otherwise every live
// write would be treated as "PG unreachable" and the guard could never recover.
func TestF291GenuineWriteStillReportsSuccess(t *testing.T) {
	d := f275NewDB(t, f275SpoolDir(t))
	expID, err := d.CreateExploration("F291 genuine", "prove a real insert reports success")
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM explorations WHERE id=$1`, expID) })

	id, deferred, err := d.Exploration(expID).AppendActivityDeferred(Activity{
		Worker: "worker", Kind: "result", Summary: "F291 genuine write",
	})
	if err != nil {
		t.Fatalf("真实写入失败: %v", err)
	}
	if deferred != nil {
		t.Fatalf("真实写进 PG 时 deferred 必须为 nil，得到 %v（否则状态机永远无法恢复）", deferred)
	}
	if id <= 0 {
		t.Fatalf("真实写入应返回 id≥1，得到 %d", id)
	}
	t.Logf("绿（恢复沿）：真实写入 id=%d deferred=nil", id)
}
