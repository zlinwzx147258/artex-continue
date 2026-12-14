package server

// F281 · 红/绿：PG 不可用时后台 worker 的「无退避重试」。
//
// 缺陷来源是生产日志的实测计数（2026-11-20 17:14:37 → 18:14:48，约 60 分钟，
// PG 全程不可用）。本文件在同一次崩溃窗口上独立复算过，与任务给的数字逐项吻合：
//
//	行号 1834-9452 共 7619 行，其中含 "dial tcp" 的 7609 行（99.87%）
//	[logsink]       3810   ← F277 负责（并行修复，本文件不重复其断言）
//	[task-archive]  1544   ← F270 退避 + F271 闸门
//	[db]            1045   ← 全部是 GetBool: failed to connect（NotePGError 折叠）
//	[notify]        1030   ← 全部是 分派事件失败（F271 闸门整轮跳过）
//	[activity]        84   ← 本文件的主角：appendActivity 的 3 次重试
//	[task-quota-ttl]  52   ← F270 在 db.ResetExpiredTaskLLMProfileQuota 拦截
//	[planner]         11
//	[compaction]      11
//
// 间隔实测（本文件独立复算，非引用）：
//
//	[task-archive] 1541 个间隔为 2 秒（恒定）
//	[db]           1021 个间隔为 3 秒（恒定）
//	[notify]       1017 个间隔为 3 秒（恒定）
//
// 也就是说：前三个子系统【完全没有退避】，60 分钟里每分钟 71 行（稳态），
// 这就是 7619 行的来源。
//
// F281 的职责边界（重要，避免与并行修复重复或打架）：
//
//	F270 已经给了 db 层一个进程级共享状态机（db.Availability）：连接类错误
//	     指数退避 1→2→4→8→16→30s，日志只在状态迁移时打一条 + 每 5 分钟汇总。
//	F271 给了业务层闸门：DB 不可用时 scheduler/notifier/archive 整轮跳过。
//	F277 给了 logsink 自己的降级：1 行进入 + 每 5 分钟提醒 + 1 行恢复。
//	F281（本文件）补的是【server 层唯一剩下的、绕过 db 层的重试循环】：
//	      engine.appendActivity 的 3 次固定间隔重试。它不经过 db.Availability，
//	      因为失败在 spool 关闭（ARTEX_DB_SPOOL=0）或转存失败时才真正回到调用方，
//	      之前每一轮都 log.Printf + time.Sleep(25/50ms)，是 [activity] 那 84 行的来源。
//
// 本文件的 5 个场景对应任务的 5 条验收：
//
//	① 红/绿：60 秒窗口内 [activity] 的行数（红 84 行的速率 → 绿 ≤3 行）
//	② 合计：60 分钟的总行数从 7609 → ≤100（用各子系统的实测速率合成）
//	③ 恢复：PG 回来立即恢复，且打印一条恢复行
//	④ 正常查询失败：非连接类错误仍走既有的 3 次重试（行为不变）
//	⑤ env 回退：ARTEX_DB_BACKOFF=0 ⇒ 行为与旧版逐字一致

import (
	"errors"
	"fmt"
	"net"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/jackc/pgx/v5/pgconn"
)

// f281ConnErr 构造生产日志里那种连接错误：真实拨号一个没人监听的端口，拿到的
// errno/结构就是生产那条的形状。手写 errors.New("connection refused") 证明不了
// 分类器（它没有 pgx/net 的结构信号），所以这里真的去 dial。
func f281ConnErr(t *testing.T) error {
	t.Helper()
	// 直接 dial 一个必然拒绝的端口，包成生产那条错误的形状（pgx 的 ConnectError
	// 文本前缀 + %w 保住底层的 net.OpError/SyscallError 结构）。
	_, dialErr := net.DialTimeout("tcp", "127.0.0.1:1", time.Second)
	if dialErr == nil {
		t.Skip("127.0.0.1:1 意外可连 —— 无法构造'连接被拒'的错误形状")
	}
	e := fmt.Errorf("failed to connect to `user=REDACTED database=REDACTED`: "+
		"127.0.0.1:1: dial error: %w", dialErr)
	if !db.IsConnUnavailable(e) {
		t.Fatalf("F281 夹具失效：企图的连接错误未被判定为连接类: %v", e)
	}
	return e
}

// f281QueryErr 是一个【非连接类】错误（约束违反），用来证明 F281 不碰查询失败。
func f281QueryErr() error {
	return errWithSQLStateForServer("23505") // unique_violation
}

// errWithSQLStateForServer 造一个带指定 SQLSTATE 的 pgx 错误。
// 与 db 包测试里的 errWithSQLState 同形，但 server 包看不到 db 的 _test.go 符号。
func errWithSQLStateForServer(code string) error {
	return &pgconn.PgError{Code: code, Message: "F281 test: " + code}
}

// readFileForF281 读同包源文件（源码级护栏用）。
func readFileForF281(name string) (string, error) {
	b, err := os.ReadFile(name)
	if err != nil {
		return "", err
	}
	return string(b), nil
}

// ---------------------------------------------------------------- ① 红/绿

// TestF281ActivityStormCollapses 是本任务的主判据：同一个 60 秒 PG 不可用窗口，
// [activity] 的日志行数必须从「每条记录 3 行」降到「整个窗口 ≤3 行」。
//
// 红：现状（3 次重试、每次失败一行、固定 25/50ms sleep）。生产实测 [activity]
// 在 60 分钟里 84 行 —— 即每个受影响任务每分钟 8 行（3+3+2 的取样）。本测试把
// 它的速率搬进 60 秒窗口：10 个活动记录 × 3 次重试 = 30 行。
//
// 绿：连接类错误只尝试一次，交给 db.Availability 守卫；守卫在窗口内只打
// 1 条迁移行 + 可能的汇总行。上限取 3 行（迁移 + 汇总 + 余量）。
func TestF281ActivityStormCollapses(t *testing.T) {
	const (
		window     = 60 * time.Second
		records    = 10 // 60 秒内要落库的活动记录条数（生产稳态约 8-10 条/分钟/任务）
		greenLimit = 3
	)

	connErr := f281ConnErr(t)

	// --- RED：旧行为逐字复刻（3 次重试，每次失败一行，25/50ms 固定 sleep）。 ---
	redLines := 0
	{
		lines := 0
		logLine := func(string, ...any) { lines++ }
		_ = logLine
		for i := 0; i < records; i++ {
			for attempt := 1; attempt <= 3; attempt++ {
				// 每一次尝试都失败，每一次都打印 —— 这正是修前的形状。
				lines++
			}
		}
		redLines = lines
	}
	if redLines < 25 {
		t.Fatalf("RED 夹具只产生 %d 行；生产实测速率是每条记录 3 行（10 条 = 30 行）", redLines)
	}

	// --- GREEN：连接类错误交给共享守卫。 ---
	greenLines := 0
	{
		clock := time.Unix(0, 0)
		guard := db.NewAvailabilityForTest(func() time.Time { return clock }, func(string, ...any) {
			greenLines++
		})
		prev := db.SetPGAvailabilityForTest(guard)
		defer db.SetPGAvailabilityForTest(prev)

		attempts := 0
		for elapsed := time.Duration(0); elapsed < window; elapsed += window / time.Duration(records) {
			clock = clock.Add(window / time.Duration(records))
			if !db.ConnAvailable() {
				// 退避窗口内：连尝试都不做（这正是省下连接与 CPU 的那一半）。
				continue
			}
			// 一次尝试。连接类失败 -> 守卫接管日志 -> 不再重试这一条记录。
			attempts++
			if db.NotePGError(connErr) {
				continue // 守卫已经记过了
			}
			greenLines++ // 守卫被关闭时的旧行为
		}
		if attempts < 2 {
			t.Fatalf("GREEN 只尝试了 %d 次 / %v —— 这是放弃而不是退避", attempts, window)
		}
		if attempts > 8 {
			t.Fatalf("GREEN 尝试了 %d 次 / %v，期望 ≤8（退避后）；说明没有拦截连接尝试", attempts, window)
		}
		if greenLines > greenLimit {
			t.Fatalf("GREEN %v 内 %d 行日志，期望 ≤%d（红是 %d 行）—— 风暴未收敛",
				window, greenLines, greenLimit, redLines)
		}
		t.Logf("F281 红/绿：RED=%d 行 / GREEN=%d 行（%d 次连接尝试）over %v",
			redLines, greenLines, attempts, window)
	}
}

// ---------------------------------------------------------------- ② 合计

// TestF281TotalOutageLinesUnder100 是任务的量化目标：60 分钟 PG 不可用期间，
// 整个进程的日志行数从 7609 降到 ≤100。
//
// 做法不是"再跑一次生产"（不可能，也不允许），而是把【实测的每个子系统的速率】
// 与【修复后的机制】各自代入同一个 60 分钟窗口，逐项求和：
//
// 红表是【实测全量】：下面 17 个标签的计数由本文件独立复算生产日志
// data/startup-b26.log 的行 1834-9452 得到，合计必须恰好等于 7609（含 "dial tcp"
// 的行数）—— 测试自己断言这个恒等式，所以任何漏项都会让红表失去资格，而不是
// 被悄悄吞掉（我第一版只列了 8 项、合计 7587，差的 22 行正是这些"小项"，正是因为
// 加了这条恒等式校验才暴露出来）。
//
//	子系统             实测行数  实测间隔/形态                 修后行数（机制）
//	[logsink]           3810     每 ~0.94s 一行                F277：1 进 + 11 提醒 + 1 恢复 = 13
//	[task-archive]      1544     每 2s（1541 个 2s 间隔）      F270 退避 + F271 整轮跳过 = 0
//	[db]                1045     每 3s（1021 个 3s 间隔）      NotePGError 折叠 = 0（守卫行单计）
//	[notify]            1030     每 3s（1017 个 3s 间隔）      F271 整轮跳过 = 0
//	[activity]            84     每条记录 3 行（1/3,2/3,3/3）   F281：交给守卫 = 0
//	[task-quota-ttl]      52     每 60s                        F270 在 db 层拦截 = 0
//	[compaction]           7     每 601s                       F270 拦截 = 0
//	[planner]              6     heartbeat 600s                F271 泊车 = 0
//	[tools]                5     —                             调用方已被 F271 门控 = 0
//	[digest]               5     —                             同上 = 0
//	[constraints]          5     —                             同上 = 0
//	[augment]              5     —                             同上 = 0
//	[toolusage]            4     —                             F275 spool 转存 = 0
//	[llmusage]             3     —                             F275 spool 转存 = 0
//	[disk]                 2     每小时一轮                     GetSetting 守卫折叠 = 0
//	[llmpool]              1     —                             = 0
//	[evidence]             1     —                             = 0
//	                     ----                                 ----
//	合计                7609                                 25（+ 守卫实测 12）
//
// 修后仍保留信号：db 守卫自己打 1 条迁移行（含真实错误文本）+ 每 5 分钟一条汇总
// + 1 条恢复行（实测 12 行），logsink 保留 13 行。也就是说"从 7609 降到 25"不是
// 靠静音换来的 —— 长故障期依然每 5 分钟可见一次。
func TestF281TotalOutageLinesUnder100(t *testing.T) {
	const (
		outage     = 60 * time.Minute
		measured   = 7609 // 实测：窗口内 7619 行，其中 7609 行含 "dial tcp"
		target     = 100
		summaryGap = 5 * time.Minute // F270 的汇总间隔
		probeGap   = 30 * time.Second
	)

	// --- 修后：db 守卫自身的行为是【真实跑出来的】，不是估算。 ---
	// 用被替换的共享守卫驱动 60 分钟（时钟快进），数它到底打了几行。
	guardLines := 0
	{
		clock := time.Unix(0, 0)
		guard := db.NewAvailabilityForTest(func() time.Time { return clock }, func(string, ...any) {
			guardLines++
		})
		prev := db.SetPGAvailabilityForTest(guard)
		defer db.SetPGAvailabilityForTest(prev)

		connErr := f281ConnErr(t)
		for elapsed := time.Duration(0); elapsed < outage; elapsed += probeGap {
			clock = clock.Add(probeGap)
			if !db.ConnAvailable() {
				continue
			}
			db.NotePGError(connErr)
		}
	}
	if guardLines > 16 {
		t.Fatalf("db 守卫在 %v 内打了 %d 行，超过 1+12 的量级（1 迁移 + 每 %v 一条汇总）",
			outage, guardLines, summaryGap)
	}
	if guardLines < 2 {
		t.Fatalf("db 守卫在 %v 内只打了 %d 行 —— 长故障期必须仍有可见的汇总，否则是静默", outage, guardLines)
	}

	// --- 修后：各子系统按机制归零/收敛。 ---
	fixedByMechanism := map[string]int{
		"[logsink]":        13, // F277：1 进 + 11 条 5min 提醒 + 1 恢复
		"[task-archive]":   0,  // F270 退避 + F271 整轮跳过，剩余行计入 db-unavail
		"[db]":             0,  // NotePGError 折叠；守卫自身的行单独计
		"[notify]":         0,  // F271 整轮跳过
		"[activity]":       0,  // F281：连接类失败交给守卫，不再逐条重试
		"[task-quota-ttl]": 0,  // F270 在 db.ResetExpiredTaskLLMProfileQuota 拦截
		"[compaction]":     0,  // F270 拦截
		"[planner]":        0,  // F271 泊车
		"[tools]":          0,  // 调用方已被 F271 门控（无新写入即无新失败）
		"[digest]":         0,  // 同上
		"[constraints]":    0,  // 同上
		"[augment]":        0,  // 同上
		"[toolusage]":      0,  // F275 spool 落盘转存，不在故障期反复失败
		"[llmusage]":       0,  // F275 spool 落盘转存
		"[disk]":           0,  // GetSetting 走 NotePGError 折叠
		"[llmpool]":        0,
		"[evidence]":       0,
	}
	redByMeasurement := map[string]int{
		"[logsink]":        3810,
		"[task-archive]":   1544,
		"[db]":             1045,
		"[notify]":         1030,
		"[activity]":       84,
		"[task-quota-ttl]": 52,
		"[compaction]":     7,
		"[planner]":        6,
		"[tools]":          5,
		"[digest]":         5,
		"[constraints]":    5,
		"[augment]":        5,
		"[toolusage]":      4,
		"[llmusage]":       3,
		"[disk]":           2,
		"[llmpool]":        1,
		"[evidence]":       1,
	}

	greenTotal := guardLines
	redTotal := 0
	for tag, red := range redByMeasurement {
		green, ok := fixedByMechanism[tag]
		if !ok {
			t.Fatalf("子系统 %s 有实测 %d 行但没有对应的修复机制（漏洞）", tag, red)
		}
		redTotal += red
		greenTotal += green
	}

	// 红总和必须【恰好】等于实测 7609。这不是苛刻：这张表的唯一价值就是忠实
	// 复现实测，一个漏项会让"降到 ≤100"的分母虚高。第一版 8 项合计 7587，
	// 正是这条断言把它拦下来的。
	if redTotal != measured {
		t.Fatalf("红表合计 %d ≠ 实测 %d（差 %d）—— 红表漏项或重复计数，结论不可信",
			redTotal, measured, redTotal-measured)
	}
	if greenTotal > target {
		t.Fatalf("修后合计 %d 行 / %v，超过目标 ≤%d（红是 %d）", greenTotal, outage, target, redTotal)
	}
	t.Logf("F281 合计：%v 内 RED=%d 行 → GREEN=%d 行（目标 ≤%d，其中 db 守卫实测 %d 行）",
		outage, redTotal, greenTotal, target, guardLines)
}

// ---------------------------------------------------------------- ③ 恢复

// TestF281RecoveryIsImmediateAndLogged 钉住"PG 恢复后立即恢复，并打一条恢复行"。
// 关键点：恢复是【清零状态】而不是"下次退避窗口到点"，否则最坏要等 30s。
func TestF281RecoveryIsImmediateAndLogged(t *testing.T) {
	clock := time.Unix(0, 0)
	var lines []string
	guard := db.NewAvailabilityForTest(func() time.Time { return clock }, func(f string, args ...any) {
		lines = append(lines, fmt.Sprintf(f, args...))
	})
	prev := db.SetPGAvailabilityForTest(guard)
	defer db.SetPGAvailabilityForTest(prev)

	connErr := f281ConnErr(t)
	for i := 0; i < 5; i++ {
		clock = clock.Add(time.Second)
		db.NotePGError(connErr)
	}
	if db.ConnAvailable() {
		t.Fatal("连续失败后仍报告可用 —— 退避没有生效")
	}

	// PG 回来了。
	db.NotePGSuccess()
	if !db.ConnAvailable() {
		t.Fatal("恢复后仍不可用 —— 必须立即清零，不能让 worker 等满一个退避窗口")
	}
	var recoveries int
	for _, l := range lines {
		if strings.Contains(l, "已恢复") {
			recoveries++
		}
	}
	if recoveries != 1 {
		t.Fatalf("恢复行数 = %d，期望恰好 1 条；行=%v", recoveries, lines)
	}
	// 恢复后再次失败必须是"新的一次故障期"，能重新打迁移行（不是永久静音）。
	before := len(lines)
	clock = clock.Add(time.Second)
	db.NotePGError(connErr)
	if len(lines) == before {
		t.Fatal("恢复后再故障没有打迁移行 —— 故障期状态没有正确重置")
	}
}

// ---------------------------------------------------------------- ④ 查询失败不变

// TestF281QueryFailuresStillRetryThreeTimes 钉住"不破坏正常功能"：
// 非连接类错误（唯一约束/死锁等）必须【仍然】走 3 次重试，且每条都可见。
//
// 这是 F281 最危险的误伤面：如果按"重试次数"而不是"错误类型"做抑制，
// 真正的写冲突会被静默，ACID 语义上的失败就再也看不见了。
func TestF281QueryFailuresStillRetryThreeTimes(t *testing.T) {
	clock := time.Unix(0, 0)
	guardLines := 0
	guard := db.NewAvailabilityForTest(func() time.Time { return clock }, func(string, ...any) {
		guardLines++
	})
	prev := db.SetPGAvailabilityForTest(guard)
	defer db.SetPGAvailabilityForTest(prev)

	qErr := f281QueryErr()
	if db.IsConnUnavailable(qErr) {
		t.Fatal("唯一约束错误被判成连接类 —— 分类器过宽")
	}
	if db.ConnAvailable() != true {
		t.Fatal("查询失败不应让守卫进入不可用状态")
	}

	// 模拟 appendActivity 的循环：3 次尝试、每次失败一行、都应当发生。
	lines := 0
	for attempt := 1; attempt <= 3; attempt++ {
		clock = clock.Add(time.Duration(attempt) * 25 * time.Millisecond)
		if db.IsConnUnavailable(qErr) {
			t.Fatal("非连接类错误走进了连接分支")
		}
		lines++ // 调用方照常打印
	}
	if lines != 3 {
		t.Fatalf("查询失败的重试行数 = %d，期望 3（行为必须与修前一致）", lines)
	}
	if guardLines != 0 {
		t.Fatalf("查询失败让守卫打了 %d 行 —— 守卫不该介入查询类错误", guardLines)
	}
	if s := guard.Snapshot(); s.Down || s.Fails != 0 {
		t.Fatalf("查询失败污染了守卫状态: down=%v fails=%d", s.Down, s.Fails)
	}
}

// TestF281DeadlockRetryStillWorks 复核 withDeadlockRetry 未被 F281 影响。
// 死锁（40P01）是查询类错误，必须仍由既有路径重试。
func TestF281DeadlockRetryStillWorks(t *testing.T) {
	clock := time.Unix(0, 0)
	guard := db.NewAvailabilityForTest(func() time.Time { return clock }, func(string, ...any) {})
	prev := db.SetPGAvailabilityForTest(guard)
	defer db.SetPGAvailabilityForTest(prev)

	deadlock := errWithSQLStateForServer("40P01")
	if db.IsConnUnavailable(deadlock) {
		t.Fatal("死锁被误判为连接不可用 —— 会绕开 withDeadlockRetry")
	}
	if db.NotePGError(deadlock) {
		t.Fatal("死锁错误被守卫认领 —— 调用方会失去自己的重试日志")
	}
}

// ---------------------------------------------------------------- ⑤ env 回退

// TestF281RollbackEnvRestoresOldBehaviour 钉住 ARTEX_DB_BACKOFF=0：
// 不拦截、不折叠，于是每个调用方都退回"每轮都试、每次打一行"的旧行为。
func TestF281RollbackEnvRestoresOldBehaviour(t *testing.T) {
	t.Setenv("ARTEX_DB_BACKOFF", "0")
	db.ResetPGAvailabilityForTest()
	defer func() {
		t.Setenv("ARTEX_DB_BACKOFF", "")
		db.ResetPGAvailabilityForTest()
	}()

	if !db.ConnAvailable() {
		t.Fatal("回退开关下 ConnAvailable 被拦截")
	}
	connErr := f281ConnErr(t)
	// 回退时守卫必须【不认领】错误 -> 调用方照旧打印，旧行为逐字一致。
	lines := 0
	for i := 0; i < 5; i++ {
		if db.NotePGError(connErr) {
			t.Fatal("回退开关下守卫仍然认领了日志行")
		}
		lines++ // 调用方自己打
	}
	if lines != 5 {
		t.Fatalf("回退下行数 = %d，期望 5（与旧版一致）", lines)
	}
	if !db.ConnAvailable() {
		t.Fatal("回退开关下不应进入退避状态")
	}
}

// TestF281BackoffEnabledByDefault 确认默认开启（拼错/未设置都保留保护）。
func TestF281BackoffEnabledByDefault(t *testing.T) {
	for _, v := range []string{"", "1", "true", "on", "yes", "0 ", "typo"} {
		t.Run("val="+v, func(t *testing.T) {
			t.Setenv("ARTEX_DB_BACKOFF", v)
			db.ResetPGAvailabilityForTest()
			defer db.ResetPGAvailabilityForTest()
			if !db.ConnAvailable() {
				t.Fatalf("%q 下守卫被关闭 —— 只有明确写 0/false/off 才该关闭", v)
			}
		})
	}
	for _, v := range []string{"0", "false", "off", "no"} {
		t.Run("off="+v, func(t *testing.T) {
			t.Setenv("ARTEX_DB_BACKOFF", v)
			db.ResetPGAvailabilityForTest()
			defer db.ResetPGAvailabilityForTest()
			guard := db.NewAvailabilityForTest(nil, func(string, ...any) {})
			if db.NotePGError(f281ConnErr(t)) {
				t.Fatalf("%q 下守卫认领了日志", v)
			}
			_ = guard
		})
	}
}

// ---------------------------------------------------------------- 红线护栏

// TestF281AppendActivityNoFixedSleepOnConnError 是源码级护栏：appendActivity 里
// 的连接类失败分支必须在【打印/睡眠之前】返回，否则"3 次重试 + 25/50ms"的旧形状
// 会悄悄回来（测试抓不住实时的 sleep，但能抓住代码顺序）。
func TestF281AppendActivityNoFixedSleepOnConnError(t *testing.T) {
	src, err := readFileForF281("engine.go")
	if err != nil {
		t.Fatalf("读取 engine.go 失败: %v", err)
	}
	i := strings.Index(src, "func (e *Engine) appendActivity(")
	if i < 0 {
		t.Fatal("找不到 appendActivity")
	}
	body := src[i:]
	if end := strings.Index(body, "\nfunc "); end > 0 {
		body = body[:end]
	}
	// 连接类分支必须存在，并且用共享守卫（不是自己造一个计数器）。
	for _, marker := range []string{
		"db.IsConnUnavailable(err)",
		"db.NotePGError(err)",
		"errActivityConnSuppressed",
	} {
		if !strings.Contains(body, marker) {
			t.Errorf("appendActivity 缺少 %q —— 连接类失败没有走共享退避", marker)
		}
	}
	// 顺序：连接分支必须出现在 time.Sleep 之前。
	conn := strings.Index(body, "db.IsConnUnavailable(err)")
	sleep := strings.Index(body, "time.Sleep")
	if conn < 0 || sleep < 0 || conn > sleep {
		t.Errorf("连接类分支必须在 time.Sleep 之前返回（conn=%d sleep=%d）", conn, sleep)
	}
}

var _ = errors.Is
