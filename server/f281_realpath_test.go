package server

// F281 · 真实代码路径的红/绿：直接驱动 shortcut 之外的 engine.appendActivity，
// 而不是在测试里模拟一个"3 次重试循环"。
//
// 为什么非要走真实路径：上面 f281_backoff_test.go 的 ① 场景把旧循环的形状复制
// 进了测试体，它能证明"形状收敛"，但不能证明**生产那份代码**收敛了。一个
// appendActivity 里的 `if` 顺序写反（先 log 再判连接类）照样能让那种测试通过。
//
// 这里用「进程活着、PostgreSQL 不在」的真实形状：*sql.DB 指向 127.0.0.1:1
// （无人监听的端口，连接立即被拒），再包成 *db.DB。它与生产 17:14:37 那次崩溃
// 对 appendActivity 来说是同一种输入：一个 IsConnUnavailable(err) 为真的失败。
//
// 绝不通过停掉 PG 来制造失败：生产库与测试库都必须继续运行。

import (
	"database/sql"
	"log"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	_ "github.com/jackc/pgx/v5/stdlib"

	"github.com/Autumn-27/artex/db"
)

// f281DeadStore 造一个 Store，它的每次写入都会因"连接不可用"而失败。
func f281DeadStore(t *testing.T) *db.ExplorationStore {
	t.Helper()
	sqlDB, err := sql.Open("pgx", "postgres://artex:placeholder@127.0.0.1:1/none?sslmode=disable&connect_timeout=1")
	if err != nil {
		t.Fatalf("打开死连接句柄失败: %v", err)
	}
	// 一条连接足够：这个夹具要证明的正是"不会堆出成百上千条重试连接"。
	sqlDB.SetMaxOpenConns(1)
	sqlDB.SetMaxIdleConns(1)
	handle := db.NewDeadHandleForTest(sqlDB)
	if handle == nil {
		t.Fatal("NewDeadHandleForTest 返回 nil")
	}
	t.Cleanup(func() { handle.Close() })
	return handle.Exploration(1)
}

// f281Engine 造一个只够驱动 appendActivity/emitActivity 的 Engine。
func f281Engine() *Engine {
	return &Engine{}
}

// f281Task 造一个 Task（ID 非数字，避免任何 runtime 查库路径）。
func f281Task(store *db.ExplorationStore) *Task {
	return &Task{ID: "f281-test", ExpID: 1, Store: store}
}

// captureLogLines 把标准 log 输出接到缓冲区并返回"行数 + 文本"的读取函数。
//
// appendActivity 用的是包级 log.Printf（与生产同一行代码），要数它的行数就必须
// 截这里的输出，而不是靠返回值猜。
func captureLogLines(t *testing.T) func() (int, string) {
	t.Helper()
	var mu sync.Mutex
	var buf strings.Builder
	log.SetOutput(f281WriterFunc(func(p []byte) (int, error) {
		mu.Lock()
		buf.Write(p)
		mu.Unlock()
		return len(p), nil
	}))
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return func() (int, string) {
		mu.Lock()
		defer mu.Unlock()
		s := buf.String()
		return strings.Count(s, "\n"), s
	}
}

type f281WriterFunc func(p []byte) (int, error)

func (f f281WriterFunc) Write(p []byte) (int, error) { return f(p) }

// TestF281RealAppendActivityGreenIsSilent 是本任务最强的一条断言：
// 在"连接不可用"的真实输入下，engine.appendActivity **一行都不打**，
// 因为失败已经被共享守卫认领（它自己会打一条迁移行）。
//
// 红：修前的 appendActivity 会对同一次调用打 3 行（第 1/3、2/3、3/3 次）。
func TestF281RealAppendActivityGreenIsSilent(t *testing.T) {
	store := f281DeadStore(t)
	e := f281Engine()
	tk := f281Task(store)

	// 守卫用可捕获的日志落点，单独数它自己的行。
	clock := time.Unix(0, 0)
	var guardMu sync.Mutex
	guardLines := 0
	guard := db.NewAvailabilityForTest(func() time.Time { return clock }, func(string, ...any) {
		guardMu.Lock()
		guardLines++
		guardMu.Unlock()
	})
	prev := db.SetPGAvailabilityForTest(guard)
	defer db.SetPGAvailabilityForTest(prev)

	lineCount := captureLogLines(t)

	start := time.Now()
	id, err := e.appendActivity(tk, db.Activity{Worker: "worker", Kind: "round", Summary: "f281 real path"})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatalf("死连接句柄下 appendActivity 返回 nil 错误（id=%d）—— 夹具没有真正让写入失败", id)
	}
	if !db.IsConnUnavailable(unwrapAll(err)) {
		t.Fatalf("appendActivity 的错误不是连接类: %v", err)
	}

	n, out := lineCount()
	if n != 0 {
		t.Fatalf("GREEN: appendActivity 在连接不可用时打了 %d 行日志，期望 0（守卫接管）:\n%s", n, out)
	}
	guardMu.Lock()
	g := guardLines
	guardMu.Unlock()
	if g == 0 {
		t.Fatal("守卫也没有打任何行 —— 故障变成完全静默，运维将失去信号")
	}

	// 旧形状（3 次 × 25/50ms sleep）至少要 75ms；连接类快速失败应当在第一次
	// 尝试后就返回，远小于那个固定开销。
	if elapsed > 70*time.Millisecond {
		t.Fatalf("连接类失败耗时 %v，接近旧版 3 次重试的 75ms —— 说明仍在进程内重试", elapsed)
	}
	t.Logf("F281 真实路径: appendActivity 日志=%d 行，守卫=%d 行，耗时=%v", n, g, elapsed.Round(time.Millisecond))
}

// TestF281RealRedShowsThreeLines 用同一夹具复刻**修前**行为并确认红是真的：
// 把守卫关掉（等价 ARTEX_DB_BACKOFF=0），appendActivity 必须退回逐条打印。
//
// 这条同时是 ⑤ 回退场景的**真实路径**证据：回退开关不是一个只在测试里成立的
// 布尔量，它真的让生产代码回到旧行为。
func TestF281RealRedShowsThreeLines(t *testing.T) {
	store := f281DeadStore(t)
	e := f281Engine()
	tk := f281Task(store)

	t.Setenv("ARTEX_DB_BACKOFF", "0")
	db.ResetPGAvailabilityForTest()
	defer func() {
		t.Setenv("ARTEX_DB_BACKOFF", "")
		db.ResetPGAvailabilityForTest()
	}()

	lineCount := captureLogLines(t)

	start := time.Now()
	_, err := e.appendActivity(tk, db.Activity{Worker: "worker", Kind: "round", Summary: "f281 red path"})
	elapsed := time.Since(start)

	if err == nil {
		t.Fatal("回退模式下死连接仍返回 nil 错误")
	}
	n, out := lineCount()
	// 3 次尝试 → 3 行（第 1/3、2/3、3/3）。允许 emitActivity 之外没有加行。
	if n < 3 {
		t.Fatalf("RED: 回退模式下只打了 %d 行，期望 3 行（与修前逐字一致）:\n%s", n, out)
	}
	if !strings.Contains(out, "写入失败") {
		t.Fatalf("RED: 回退模式下的日志文本不含 '写入失败'，形状与修前不一致:\n%s", out)
	}
	// 旧形状必然包含 25+50 = 75ms 的固定 sleep。
	if elapsed < 70*time.Millisecond {
		t.Fatalf("RED: 回退模式耗时 %v < 75ms —— 旧版固定 sleep 没有复现", elapsed)
	}
	t.Logf("F281 回退: %d 行 / %v（与修前一致）", n, elapsed.Round(time.Millisecond))
}

// TestF281RealEmitActivityDoesNotAddDropLine 验证抑制贯穿到 emitActivity：
// 连接类失败不应再额外打"丢弃活动记录"那行（否则守卫的 1 行 + 每记录的 1 行
// 仍然是每记录 1 行的风暴）。
func TestF281RealEmitActivityDoesNotAddDropLine(t *testing.T) {
	store := f281DeadStore(t)
	e := f281Engine()
	tk := f281Task(store)

	clock := time.Unix(0, 0)
	guard := db.NewAvailabilityForTest(func() time.Time { return clock }, func(string, ...any) {})
	prev := db.SetPGAvailabilityForTest(guard)
	defer db.SetPGAvailabilityForTest(prev)

	lineCount := captureLogLines(t)

	for i := 0; i < 5; i++ {
		clock = clock.Add(200 * time.Millisecond)
		e.emitActivity(tk, db.Activity{Worker: "worker", Kind: "tool_use", Tool: "x", Summary: "f281 emit"})
	}
	n, out := lineCount()
	if n != 0 {
		t.Fatalf("emitActivity 在连接不可用时打了 %d 行，期望 0:\n%s", n, out)
	}
	// 丢弃计数必须仍然累加 —— 不打印 ≠ 不记账。
	if v, ok := e.dropCnt.Load(tk.ID); ok {
		if got := *(v.(*int64)); got < 5 {
			t.Fatalf("丢弃计数 = %d，期望 ≥5（日志抑制不能变成账目丢失）", got)
		}
	} else {
		t.Fatal("丢弃计数没有建立 —— 记账在抑制分支里被跳过了")
	}
}

// unwrapAll 逐层展开包装，供 db.IsConnUnavailable 判定底层结构。
func unwrapAll(err error) error {
	for {
		u := errorsUnwrap(err)
		if u == nil {
			return err
		}
		err = u
	}
}

// errorsUnwrap 隔离 errors.Unwrap 的 import（本文件其它辅助不必引 errors）。
func errorsUnwrap(err error) error { return unwrapOnce(err) }

func unwrapOnce(err error) error {
	type unwrapper interface{ Unwrap() error }
	if u, ok := err.(unwrapper); ok {
		return u.Unwrap()
	}
	return nil
}
