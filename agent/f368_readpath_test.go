package agent

// F368 · 红/绿（agent 侧）：digest 与 constraints 两个读路径不查 db.ConnAvailable()。
//
// 生产实测 startup-b30.log，22:02:47→22:04:23（PG 全程拒连，567 行窗口）：
//
//	[digest]       49 行  ← 「读取 active digests 失败」逐次打印
//	[constraints]  49 行  ← constraintBlock → ListConstraints 逐次打印
//
// 两条都是【每轮都尝试连库、失败就打一行】，F281 的折叠只覆盖了它认识的路径。
//
// ⚠️ 不伪造错误、不停止任何 PG：用「指向无人监听端口」的死句柄造真实连接拒绝
// （与 R339/R357 现场同一种输入），并用共享状态机 + 注入时钟把窗口快进 90 秒，
// 绝不真等 90 秒。
//
// ⚠️ R359 的批评：F291 栽在单线程模拟（121→2）对不上实测（448→564）。此处必须是
// 【并发 worker × 调用点】，故 48 个 goroutine 同时压，对齐生产 ~50 worker 泊车。

import (
	"database/sql"
	"log"
	"os"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// f368AgWorkers 对齐生产实测并发度。
const f368AgWorkers = 48

// f368AgSink 线程安全地收集标准 logger 的输出。
type f368AgSink struct {
	mu  sync.Mutex
	buf strings.Builder
}

func (s *f368AgSink) Write(p []byte) (int, error) {
	s.mu.Lock()
	s.buf.Write(p)
	s.mu.Unlock()
	return len(p), nil
}

func (s *f368AgSink) lines() (int, string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	v := s.buf.String()
	return strings.Count(v, "\n"), v
}

func f368CaptureLogsAgent(t *testing.T) *f368AgSink {
	t.Helper()
	s := &f368AgSink{}
	log.SetOutput(s)
	t.Cleanup(func() { log.SetOutput(os.Stderr) })
	return s
}

// f368DeadStoreAgent 造一个每次查询都因「连接不可用」而失败的 store。
func f368DeadStoreAgent(t *testing.T) *db.DB {
	t.Helper()
	sqlDB, err := sql.Open("pgx", "postgres://artex:placeholder@127.0.0.1:1/none?sslmode=disable&connect_timeout=1")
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

// f368Head 取前 n 行用于报错时展示。
func f368Head(s string, n int) string {
	lines := 0
	for i := 0; i < len(s); i++ {
		if s[i] == '\n' {
			lines++
			if lines >= n {
				return s[:i]
			}
		}
	}
	return s
}

// TestF368AgentReadPathsRedGreen 同时压 digest 与 constraints 两个读点。
//
// RED（修前）：48 并发 × 2 读点 → 96 行。
// GREEN（修后）：0 行 —— 退避窗口内直接跳过，用默认值。
func TestF368AgentReadPathsRedGreen(t *testing.T) {
	sink := f368CaptureLogsAgent(t)
	dead := f368DeadStoreAgent(t)
	store := dead.Exploration(1)

	// 把共享状态机按进「退避窗口内」，并冻结时钟使窗口在测试期间永不到期
	// —— 等价于生产的 90 秒停机，但不需要真等。
	// 回退开关 ARTEX_DB_BACKOFF=0 的语义就是"退回修前行为：每个调用方自己打日志"。
	// 那时本用例必然红，但那是开关的**预期效果**，不是缺陷 —— 诚实跳过而不是
	// 报假失败，也不要为了让它绿去改断言。
	if v := strings.ToLower(strings.TrimSpace(os.Getenv("ARTEX_DB_BACKOFF"))); v == "0" || v == "false" || v == "off" || v == "no" {
		t.Skip("ARTEX_DB_BACKOFF 已关闭退避守卫，本用例断言的是守卫生效时的行为")
	}
	frozen := time.Date(2026, 11, 21, 22, 2, 47, 0, time.UTC)
	avail := db.NewAvailabilityForTest(func() time.Time { return frozen }, nil)
	prev := db.SetPGAvailabilityForTest(avail)
	t.Cleanup(func() { db.SetPGAvailabilityForTest(prev) })

	// 用一次真实的连接拒绝把状态机推进 down（不是伪造的错误类型）。
	if _, err := store.ListConstraints(); err == nil {
		t.Fatal("死句柄竟然查询成功，夹具失效")
	} else if !db.NotePGError(err) {
		t.Fatalf("死句柄的错误未被识别为连接不可用: %v", err)
	}
	if db.ConnAvailable() {
		t.Fatal("状态机未被推进退避窗口，夹具失效")
	}

	var wg sync.WaitGroup
	for i := 0; i < f368AgWorkers; i++ {
		wg.Add(1)
		go func() {
			defer wg.Done()
			// ① digest 读路径（coldDigestsRecent 内部自带日志）
			coldDigestsRecent(store, 5)
			// ② constraints 读路径 —— 走**生产调用点同一判定**（planner/worker
			//    里就是 `if !constraintReadAlreadyAccounted(cerr)`），不是测试
			//    自己复制一份日志语句。
			if _, err := constraintBlock(store); err != nil {
				if !constraintReadAlreadyAccounted(err) {
					log.Printf("[constraints] worker exp=%d: %v", store.ID(), err)
				}
			}
		}()
	}
	wg.Wait()

	n, out := sink.lines()
	t.Logf("F368 agent 读路径（digest+constraints）× %d 并发 = %d 行", f368AgWorkers, n)
	if n > 0 {
		t.Logf("前几行：\n%s", f368Head(out, 6))
	}
	// 目标：可消除部分 ≤2 行（允许一次状态迁移提示）
	if n > 2 {
		t.Errorf("F368 红：并发 %d worker 下 digest+constraints 打了 %d 行（目标 ≤2）", f368AgWorkers, n)
	}
}
