package agent

// F373 · 红/绿（agent 侧）：两个读调用点的判据必须成立、且红/绿两侧都活着。
//
// R371 指出的残留三处，agent/ 包占两处：
//
//	agent/constraints.go:58   constraintBlock() → ts.ListConstraints()
//	agent/tools_digest.go:85  coldDigestsRecent() → store.ActiveDigests()
//
// 这两处**当前**没有缓存，所以 err==nil 确实等于"这次 Query 在 PG 上成功了"。
// 但那只是今天的运气，不是契约 —— 缺陷模式已经用三次实测证明它会被下一次
// 优化顺手破坏（F291 的 spool、F368 的 agentCache，都是"顺手让函数提前返回 nil"）。
//
// 本文件把两侧都钉住：
//
//	绿：没发起 SQL（前置拦截 / 死句柄失败）⇒ 状态机保持 down，不许被清零；
//	红：把"读成功就恢复"这条判据变成无条件恢复 ⇒ 上面的绿立刻变红。
//
// 正面：真发起 SQL 且成功 ⇒ 必须恢复（否则修法就变成"永不恢复"，那是另一种故障）。

import (
	"database/sql"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// f373AgentGuard 造时钟可控、日志静默的守卫并装成进程级单例。
func f373AgentGuard(t *testing.T) (*time.Time, func()) {
	t.Helper()
	clock := time.Date(2026, 11, 21, 23, 40, 0, 0, time.UTC)
	guard := db.NewAvailabilityForTest(func() time.Time { return clock }, func(string, ...any) {})
	prev := db.SetPGAvailabilityForTest(guard)
	return &clock, func() { db.SetPGAvailabilityForTest(prev) }
}

// f373AgentRequireBackoffOn 见 server 侧同名函数：回退开关关闭时断言不可区分。
func f373AgentRequireBackoffOn(t *testing.T) {
	t.Helper()
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("ARTEX_DB_BACKOFF"))); v == "0" ||
		v == "false" || v == "off" || v == "no" {
		t.Skip("ARTEX_DB_BACKOFF 已关闭退避守卫，本用例断言的是守卫生效时的行为")
	}
}

// f373AgentLiveStore 打开测试库并建一个临时 task/exploration。
func f373AgentLiveStore(t *testing.T) (*db.DB, *db.ExplorationStore) {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		f178DBUnavailable(t, err)
	}
	d, err := db.Open(dsn)
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _ = d.Close() })
	task, err := d.CreateTaskWithOptions("f373 read path criteria", "criteria", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	return d, d.Exploration(task.ExplorationID)
}

// f373ForceDownAgent 用真实连接拒绝把状态机推进 down。
// 调用前必须已经把句柄换成死句柄（见 f373SwapToDeadHandle）。
func f373ForceDownAgent(t *testing.T, d *db.DB) int {
	t.Helper()
	if _, _, err := d.GetSetting("f373_force_down"); err == nil {
		t.Fatal("死句柄竟然查询成功，夹具失效")
	} else if !db.NotePGError(err) {
		t.Fatalf("死句柄的错误未被识别为连接不可用: %v", err)
	}
	snap := db.AvailabilitySnapshotNow()
	if !snap.Down {
		t.Fatal("状态机未进入 down，夹具失效")
	}
	return snap.Fails
}

// f373SwapToDeadHandle 把底层句柄换成指向无人监听端口的死句柄。
// 不用 Close()：database/sql 关闭后返回未导出的 "sql: database is closed"，
// 它不属于 IsConnUnavailable 的任何一类（本轮实测在此红过一次），状态机推不动。
func f373SwapToDeadHandle(t *testing.T, d *db.DB) {
	t.Helper()
	sqlDB, err := sql.Open("pgx", "postgres://artex:x@127.0.0.1:1/none?sslmode=disable&connect_timeout=1")
	if err != nil {
		t.Fatalf("构造死连接句柄失败: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	t.Cleanup(func() { sqlDB.Close() })
	d.DB = sqlDB
}

// TestF373AgentReadPathsDoNotRecoverWithoutSQL 是绿：两个 agent 读点在没有真正
// 发出 SQL 的路径上不许恢复状态机。
//
// 三种"没发起 SQL"的情形都压一遍，因为它们的短路位置各不相同：
//
//	① 退避窗口内的前置拦截（constraints.go:47 / tools_digest.go:70）—— 直接 return；
//	② 真发起了但失败了（死句柄）—— 错误分支 return，走 NotePGError；
//	③ 窗口到期后放行、查询再次失败 —— 状态机应继续累积失败而不是被清零。
func TestF373AgentReadPathsDoNotRecoverWithoutSQL(t *testing.T) {
	f373AgentRequireBackoffOn(t)
	clock, restore := f373AgentGuard(t)
	defer restore()

	d, store := f373AgentLiveStore(t)

	// ① 窗口内：前置拦截，压根不发起 SQL。
	// 先垫一次死句柄失败把状态机推进 down —— 顺序不能反：GetSetting 在活库上会
	// 成功，那样根本没有失败可记（本轮实测在此红过一次）。换成死句柄之后再垫，
	// 拿到的就是与现场同类的真实 ConnectError。
	f373SwapToDeadHandle(t, d)
	f373ForceDownAgent(t, d)
	before := db.AvailabilitySnapshotNow()

	for i := 0; i < 5; i++ {
		if _, err := constraintBlock(store); err != nil && !constraintReadAlreadyAccounted(err) {
			t.Fatalf("窗口内不应出现未归类的错误: %v", err)
		}
		coldDigestsRecent(store, 5)
	}
	mid := db.AvailabilitySnapshotNow()
	if !mid.Down || mid.Fails != before.Fails {
		t.Fatalf("F373 红：前置拦截（未发起 SQL）改变了状态机 —— down %v→%v, fails %d→%d",
			before.Down, mid.Down, before.Fails, mid.Fails)
	}

	// ② 窗口外但连接仍是死的：真发起了 SQL，失败必须只累加、绝不清零。
	*clock = clock.Add(35 * time.Second)
	if !db.ConnAvailable() {
		t.Fatal("窗口未到期，查询会被拦截 —— 那样测不到「真发起并失败」这一半")
	}
	if _, err := constraintBlock(store); err == nil {
		t.Fatal("死句柄的 ListConstraints 竟然成功，夹具失效")
	}
	coldDigestsRecent(store, 5)
	after := db.AvailabilitySnapshotNow()
	if !after.Down {
		t.Fatalf("F373 红：发起后失败（err!=nil）竟然把状态机清成可用 —— down=%v fails=%d。"+
			"这是 F291 形状的镜像：失败被读成恢复", after.Down, after.Fails)
	}
	if after.Fails <= mid.Fails {
		t.Fatalf("F373：失败的查询必须计入状态机（fails %d→%d）", mid.Fails, after.Fails)
	}
	t.Logf("GREEN：三种未成功路径均未恢复（fails %d→%d→%d）", before.Fails, mid.Fails, after.Fails)
}

// TestF373AgentReadPathsRecoverOnRealSQLSuccess 是红侧的对照：真成功必须恢复。
//
// 这条用例是"别把恢复信号修死"的护栏。删掉调用点也能让上一条变绿，但那是把
// 一个缺陷换成另一个（永不恢复 ⇒ down 状态与真实可用性脱钩，退避窗口只增不减）。
func TestF373AgentReadPathsRecoverOnRealSQLSuccess(t *testing.T) {
	f373AgentRequireBackoffOn(t)
	clock, restore := f373AgentGuard(t)
	defer restore()

	d, store := f373AgentLiveStore(t)
	// 同样先垫一次失败把状态机压成 down，再把句柄**换回活库**：这样窗口到期后的
	// 查询就是真实发往 PG 的 SELECT，而不是被前置拦截跳过。
	dead := f373DeadHandle(t)
	pgDB := d.DB
	d.DB = dead.DB
	downFails := f373ForceDownAgent(t, d)
	d.DB = pgDB
	if downFails < 1 {
		t.Fatal("失败计数未累积，夹具失效")
	}
	if !db.AvailabilitySnapshotNow().Down {
		t.Fatal("换回活库不该改变状态机 —— 换句柄本身不是一次成功访问")
	}

	// 窗口到期后查询放行，且库是活的 ⇒ ListConstraints 真的发出 SELECT 并成功，
	// constraintBlock 里的 F373-SQL-OK 那行应当恢复状态机。
	*clock = clock.Add(35 * time.Second)
	if !db.ConnAvailable() {
		t.Fatal("窗口未到期，查询会被前置拦截 —— 测不到真实 SQL")
	}
	if _, err := store.ListConstraints(); err != nil {
		f178DBUnavailable(t, err)
	}
	_ = d
	if _, err := constraintBlock(store); err != nil {
		t.Fatalf("活库读约束不应失败: %v", err)
	}

	snap := db.AvailabilitySnapshotNow()
	if snap.Down {
		t.Fatalf("F373：真的发起并成功了 SQL，状态机却没恢复（down=%v）—— 恢复信号被修死了", snap.Down)
	}
	if snap.Fails != 0 {
		t.Fatalf("F373：恢复后失败计数应清零，得到 %d", snap.Fails)
	}
	t.Log("GREEN：真实 SQL 成功后 agent 读路径恢复状态机（down=false, fails=0）")
}

// f373DeadHandle 造一个独立的死句柄（不复用 f368 的夹具，避免跨用例的状态机
// 依赖：f368DeadStoreAgent 会 Close 其句柄，语义上属于那个用例）。
func f373DeadHandle(t *testing.T) *db.DB {
	t.Helper()
	sqlDB, err := sql.Open("pgx", "postgres://artex:x@127.0.0.1:1/none?sslmode=disable&connect_timeout=1")
	if err != nil {
		t.Fatalf("构造死连接句柄失败: %v", err)
	}
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	d := db.NewDeadHandleForTest(sqlDB)
	if d == nil {
		t.Fatal("NewDeadHandleForTest 返回 nil")
	}
	t.Cleanup(func() { d.Close() })
	return d
}
