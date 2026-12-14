package server

// F372 · F4 的红/绿：db.Availability 必须在 /api/health 里有出口。
//
// 缺陷（R367）：进程里有两个判断「PG 可用吗」的状态机，而 health 只暴露了 dbGate
// 那一个。db.Availability 是把 R357 的 448 行日志折成 2 行的那个状态机，R359 验收
// 时只能靠**数日志行**才知道 fails=152。更实际的风险：两者可以一个 down 一个 up
// （闸门 5s 探测已恢复，退避窗口仍在计 30s），而没有任何响应能看出这个分歧。
//
// 修法：health（与 ready，共用 dbGateHealthFields）的 db 对象里加 availability 子对象。

import (
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// TestF372HealthExposesAvailability 是 F4 的绿：字段存在且值**真实**（来自状态机）。
func TestF372HealthExposesAvailability(t *testing.T) {
	// 私有状态机，避免污染共享单例。
	clock := time.Unix(1700000000, 0)
	guard := db.NewAvailabilityForTest(func() time.Time { return clock }, func(string, ...any) {})
	prev := db.SetPGAvailabilityForTest(guard)
	t.Cleanup(func() { db.SetPGAvailabilityForTest(prev) })

	now := time.Unix(1700000000, 0)
	view := dbGateHealthFields(dbGateView{State: dbGateStateOK}, now)

	av, ok := view["availability"].(map[string]any)
	if !ok {
		t.Fatalf("红：db.availability 子对象不存在（得到 %T）—— 448 行的状态机在 health 上不可观测",
			view["availability"])
	}
	if _, ok := av["down"]; !ok {
		t.Fatalf("availability 缺 down 字段: %v", av)
	}
	if _, ok := av["fails"]; !ok {
		t.Fatalf("availability 缺 fails 字段: %v", av)
	}
	t.Logf("绿：health 暴露 availability=%v", av)
}

// TestF372HealthAvailabilityReflectsOutage 钉住"值真实"：状态机 down 时
// down=true 且 next_probe_in_s 反映真实退避窗口（而不是恒 0/恒 false 的摆设）。
func TestF372HealthAvailabilityReflectsOutage(t *testing.T) {
	clock := time.Unix(1700000000, 0)
	guard := db.NewAvailabilityForTest(func() time.Time { return clock }, func(string, ...any) {})
	prev := db.SetPGAvailabilityForTest(guard)
	t.Cleanup(func() { db.SetPGAvailabilityForTest(prev) })

	// 先确认健康态：down=false，且不给 next_probe_in_s（up 时该值无意义）。
	view := dbGateHealthFields(dbGateView{State: dbGateStateOK}, clock)
	av := view["availability"].(map[string]any)
	if av["down"] != false {
		t.Fatalf("健康态 down 应为 false，得到 %v", av["down"])
	}
	if _, present := av["next_probe_in_s"]; present {
		t.Fatalf("up 时不该给 next_probe_in_s（probeAt 是零值，算出来是负数）: %v", av)
	}
	t.Logf("绿（健康态）：down=false fails=%v", av["fails"])

	// 用死句柄的写入把 guard 按进 down（F291 的接线就是这样触发的）：
	// 指向 127.0.0.1:1 的真实连接拒绝，不碰任何 PG 进程。
	// 必须挂一个临时 spool 目录，否则 spool 未启用、写入直接返回 err（不接管）。
	d := f275DeadDBForServer(t)
	d.SetSpoolDataDir(t.TempDir())
	if _, err := d.Exploration(1).AppendActivity(db.Activity{Worker: "w", Kind: "tool_use"}); err != nil {
		t.Fatalf("spool 接管时应返回 nil，得到 %v", err)
	}

	clock = clock.Add(2 * time.Second)
	view = dbGateHealthFields(dbGateView{State: dbGateStateOK}, clock)
	av = view["availability"].(map[string]any)
	if av["down"] != true {
		t.Fatalf("红：PG 不可达后 availability.down 应为 true，得到 %v（值不真实=摆设）", av["down"])
	}
	fails, _ := av["fails"].(int)
	if fails < 1 {
		t.Fatalf("availability.fails 应为 ≥1，得到 %v", av["fails"])
	}
	secs, ok := av["next_probe_in_s"].(int)
	if !ok {
		t.Fatalf("down 时必须给 next_probe_in_s: %v", av)
	}
	if secs < 0 {
		t.Fatalf("next_probe_in_s 不能为负，得到 %d", secs)
	}
	t.Logf("绿（故障态）：down=true fails=%d next_probe_in_s=%d", fails, secs)
}

// TestF372HealthAvailabilityShowsDisabledFlag 钉住回退开关的可观测性：
// ARTEX_DB_BACKOFF=0 时 down 恒 false、fails 恒 0 —— 不说明"数据库没问题"，
// 只说明"没人记账"。运维必须能从 health 看出这件事。
func TestF372HealthAvailabilityShowsDisabledFlag(t *testing.T) {
	t.Setenv("ARTEX_DB_BACKOFF", "0")
	guard := db.NewAvailabilityForTest(nil, func(string, ...any) {})
	prev := db.SetPGAvailabilityForTest(guard)
	t.Cleanup(func() { db.SetPGAvailabilityForTest(prev) })

	view := dbGateHealthFields(dbGateView{State: dbGateStateOK}, time.Now())
	av := view["availability"].(map[string]any)
	if av["disabled"] != true {
		t.Fatalf("ARTEX_DB_BACKOFF=0 时 availability.disabled 应为 true，得到 %v "+
			"（否则运维会把「没人记账」误读成「数据库健康」）", av["disabled"])
	}
	t.Logf("绿：保护关闭时 health 暴露 disabled=true")
}

// TestF372HealthAvailabilityIsPureMemory 钉住"handler 里不许有 I/O"的硬约束。
//
// 判定方式：状态机处于 down 且 probeAt 在未来时连续取快照 —— 若实现去碰了
// 数据库/磁盘，本用例在 PG 不可达的机器上会挂住或变慢。这里用纯粹的时间上界
// 表达：1000 次快照必须远快于一次网络往返。
func TestF372HealthAvailabilityIsPureMemory(t *testing.T) {
	guard := db.NewAvailabilityForTest(nil, func(string, ...any) {})
	prev := db.SetPGAvailabilityForTest(guard)
	t.Cleanup(func() { db.SetPGAvailabilityForTest(prev) })

	start := time.Now()
	for i := 0; i < 1000; i++ {
		_ = dbGateHealthFields(dbGateView{State: dbGateStateOK}, time.Now())
	}
	elapsed := time.Since(start)
	if elapsed > 2*time.Second {
		t.Fatalf("1000 次 health 字段构造耗时 %v —— availability 子对象不允许做 I/O", elapsed)
	}
	t.Logf("绿：1000 次构造耗时 %v（纯内存读）", elapsed.Round(time.Microsecond))
}
