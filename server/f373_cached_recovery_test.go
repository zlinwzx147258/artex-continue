package server

// F373 · 红/绿（server 侧）：缓存命中 ≠ PG 恢复。本文件是 R371 实测的固化。
//
// R371 的原话与实测：
//
//	「同样形状仍残留在 constraints.go:58、tools_digest.go:85、assembly.go:284 ——
//	 当前这三处没有缓存，所以属于潜在问题，但已证明一旦加缓存就会致命，
//	 与 F291『spool 的 nil 被当恢复』同源。」
//	「死句柄 + 缓存命中 ⇒ 返回 (row,nil)，全程未访问 PG；
//	 复刻旧版 assembly.go:50 无条件 NotePGSuccess() 后 ConnAvailable() false→true。」
//
// 这两个用例把"死句柄 + 缓存命中"这个形状做成可执行断言，并且**不伪造错误**：
// 死连接用的是「把真句柄关掉」——查询拿到 sql.ErrConnDone，与 R339/R357 现场
// 同一种输入（IsConnUnavailable 的第 (4) 类）。缓存则是真实 GetAgentByKey 的
// 进程内缓存（db/agentcache.go），不是测试自己造的一个 bool。
//
// 判定口径（本任务的核心）：
//
//	① 这条路径真的发起了 SQL 吗？
//	② 发起了 + 成功  ⇒ 可以 NotePGSuccess（恢复）
//	③ 没发起（缓存命中／前置拦截／spool 接管） ⇒ 绝不能 NotePGSuccess
//
// GREEN 断言的是 ③；同时用 TestF373RealSQLSuccessStillRecovers 单独断言 ② 仍然是
// 活的 —— 否则"把恢复信号全删掉"也能让 ③ 变绿，那是假绿。

import (
	"context"
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// f373Clock 造一个时钟可控、日志静默的守卫并装成进程级单例。
func f373Clock(t *testing.T) (*time.Time, func()) {
	t.Helper()
	clock := time.Date(2026, 11, 21, 23, 40, 0, 0, time.UTC)
	guard := db.NewAvailabilityForTest(func() time.Time { return clock }, func(string, ...any) {})
	prev := db.SetPGAvailabilityForTest(guard)
	return &clock, func() { db.SetPGAvailabilityForTest(prev) }
}

// f373RequireBackoffOn 在 ARTEX_DB_BACKOFF=0（现场回退开关）时跳过：
// 那时状态机恒 disabled，"不该恢复"与"不会恢复"不可区分，断言就成了假绿。
func f373RequireBackoffOn(t *testing.T) {
	t.Helper()
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("ARTEX_DB_BACKOFF"))); v == "0" ||
		v == "false" || v == "off" || v == "no" {
		t.Skip("ARTEX_DB_BACKOFF 已关闭退避守卫，本用例断言的是守卫生效时的行为")
	}
}

// f373OpenLive 打开测试库；不可用时按仓库既定策略 skip（ARTEX_REQUIRE_TEST_DB=1 则失败）。
func f373OpenLive(t *testing.T) *db.DB {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		f169DBUnavailable(t, err)
	}
	pg, err := db.Open(dsn)
	if err != nil {
		f169DBUnavailable(t, err)
	}
	return pg
}

// f373WarmAgentCache 预热 planner 的缓存行并返回它。第二次读是**缓存命中**，
// 真实实现里这条路不发 SQL（db/agentcache.go 的 agentCacheLookup 快路径）。
func f373WarmAgentCache(t *testing.T, pg *db.DB) *db.Agent {
	t.Helper()
	first, err := pg.GetAgentByKey("planner")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	if first == nil {
		t.Skip("测试库里没有 planner agent（seed 未跑），跳过")
	}
	second, err := pg.GetAgentByKey("planner")
	if err != nil {
		t.Fatalf("第二次（应命中缓存）返回错误: %v", err)
	}
	if second == nil {
		t.Fatal("缓存命中返回 nil（负缓存？），夹具失效 —— 后面的用例会假绿")
	}
	return second
}

// TestF373CacheHitDoesNotRecover 是 R371 实验的可执行版本（③ 的绿）。
//
// 步骤严格照 R371：
//  1. 活库读一次、再读一次 ⇒ 缓存已热（第二次没发 SQL）；
//  2. 把句柄**关掉** ⇒ 之后任何真 SQL 都以 sql.ErrConnDone 失败；
//  3. 用这个失败把状态机推进退避（真实分类，不伪造错误类型）；
//  4. 快进时钟让退避窗口到期 ⇒ ConnAvailable() 回到 true（这一步很关键：
//     否则前置拦截会挡掉一切，用例就测不到"已进入路径"的情形）；
//  5. 走生产接线 wireAgentAugment → GetAgentByKey：命中缓存，返回 (row, nil)，
//     **全程未访问 PG**；
//  6. 断言状态机仍然是 down。
//
// RED（复刻旧版 assembly.go:50 的无条件 db.NotePGSuccess()）：第 6 步的 down
// 会变 false —— 未发生的成功被读成恢复，退避窗口被清零。本轮实测记录见
// F373 的红/绿验证用例。
func TestF373CacheHitDoesNotRecover(t *testing.T) {
	f373RequireBackoffOn(t)
	clock, restore := f373Clock(t)
	defer restore()

	pg := f373OpenLive(t)
	orig := pg.DB
	t.Cleanup(func() { orig.Close() })
	f373WarmAgentCache(t, pg)

	// --- 2/3: 把底层句柄换成"必失败"的死句柄，用真实失败推进状态机 ---
	//
	// 不 Close() 原句柄来造失败：Close() 之后 database/sql 返回的是未导出的
	// "sql: database is closed"，它不属于 IsConnUnavailable 的任何一类，状态机
	// 不会被推进（实测就是在这里红过一次）。换成指向 127.0.0.1:1（无人监听）的
	// 死句柄，拿到的是与 R339/R357 现场同一类 ConnectError —— 这才是夹具该有的
	// 形状，也正是 R371 说的「死句柄 + 缓存命中」。
	sqlDB, err := sql.Open("pgx", "postgres://artex:x@127.0.0.1:1/none?sslmode=disable&connect_timeout=1")
	if err != nil {
		t.Fatalf("构造死连接句柄失败: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	pg.DB = sqlDB // 底层换死；agentCache 仍在 pg 上 ⇒ 缓存命中、SQL 必失败

	_, _, qerr := pg.GetSetting("f373_never_used")
	if qerr == nil {
		t.Fatal("死句柄竟然查询成功，夹具失效")
	}
	if !db.NotePGError(qerr) {
		t.Fatalf("死句柄的错误未被识别为连接不可用（%v）——夹具失效", qerr)
	}
	if db.ConnAvailable() {
		t.Fatal("状态机未进入退避窗口，夹具失效")
	}
	downFails := db.AvailabilitySnapshotNow().Fails

	// --- 4: 快进一个窗口，让前置拦截放行，从而真正进入"缓存命中"这条路径 ---
	*clock = clock.Add(35 * time.Second)
	if !db.ConnAvailable() {
		t.Fatalf("快进 35s 后退避窗口应已到期（ConnAvailable 应回到 true）—— 否则用例测不到入口")
	}

	// --- 5: 生产接线 + 缓存命中 ---
	prevAugment := agent.ToolAugment
	t.Cleanup(func() { agent.ToolAugment = prevAugment })
	wireAgentAugment(pg, t.TempDir(), nil)
	if agent.ToolAugment == nil {
		t.Fatal("接线失败：agent.ToolAugment 仍为 nil，测试会假绿")
	}

	// 先单独确认"这条路真的命中缓存、真的没发 SQL"：有缓存则 err==nil 且非 nil，
	// 而已经关掉的句柄不可能让它成功 —— 只有缓存能做到这一点。
	hit, err := pg.GetAgentByKey("planner")
	if err != nil {
		t.Fatalf("期望缓存命中（不发 SQL），却拿到错误 %v —— 若这里是错误，说明缓存没命中，用例前提不成立", err)
	}
	if hit == nil {
		t.Fatal("期望命中正缓存，却拿到 nil")
	}

	for i := 0; i < 8; i++ {
		agent.ToolAugment(context.Background(), "planner")
		*clock = clock.Add(time.Second)
	}

	// --- 6: 断言 ---
	after := db.AvailabilitySnapshotNow()
	if !after.Down {
		t.Fatalf("F373 红：缓存命中（全程未访问 PG）之后状态机被清成可用 —— down %v→%v，fails %d→%d。"+
			"这就是 F291/R371 的同一缺陷形状：未发生的成功事件被读成 PG 恢复，退避窗口永远升不上去",
			true, after.Down, downFails, after.Fails)
	}
	if after.Fails != downFails {
		t.Fatalf("F373：没发起 SQL 的路径不应改变失败计数（%d→%d）", downFails, after.Fails)
	}
	t.Logf("GREEN：缓存命中 ×8 次后仍 down（fails=%d，NextProbeIn=%v）", after.Fails, after.NextProbeIn)
}

// TestF373RealSQLSuccessStillRecovers 是 ②：真发起了 SQL 且成功 ⇒ 必须恢复。
//
// 这个用例存在的理由很实在：把调用点全删掉也能让上面那个用例变绿。恢复信号必须
// 有"活的"一侧，否则修法就是把缺陷换成了"永远不恢复"—— 那是另一种故障。
func TestF373RealSQLSuccessStillRecovers(t *testing.T) {
	f373RequireBackoffOn(t)
	clock, restore := f373Clock(t)
	defer restore()

	dead := f275DeadDBForServer(t)
	if _, _, err := dead.GetSetting("f373_force_down"); err == nil {
		t.Fatal("死句柄竟然查询成功，夹具失效")
	} else if !db.NotePGError(err) {
		t.Fatalf("死句柄的错误未被识别为连接不可用: %v", err)
	}
	if !db.AvailabilitySnapshotNow().Down {
		t.Fatal("前置状态未 down，夹具失效")
	}

	// 活库 + 窗口到期 ⇒ GetBool 真的发出 SELECT 并成功（db/settings.go:76 那处
	// NotePGSuccess 正是为此存在）。
	pg := f373OpenLive(t)
	t.Cleanup(func() { pg.Close() })
	*clock = clock.Add(35 * time.Second)
	if !db.ConnAvailable() {
		t.Fatal("窗口未到期，查询会被前置拦截跳过 —— 那样就测不到真实 SQL")
	}
	_ = pg.GetBool("f373_setting_that_may_not_exist", false)

	snap := db.AvailabilitySnapshotNow()
	if snap.Down {
		t.Fatalf("F373：真的发起并成功了 SQL，状态机却没恢复（down=%v fails=%d）—— 恢复信号被修死了",
			snap.Down, snap.Fails)
	}
	if snap.Fails != 0 {
		t.Fatalf("F373：恢复后失败计数应清零，得到 %d", snap.Fails)
	}
	t.Log("GREEN：真实 SQL 成功后状态机恢复（down=false, fails=0）")
}
