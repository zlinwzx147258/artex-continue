package server

import (
	"context"
	"errors"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// =====================================================================
// R103 §7-① ④ ③ · 三个残留缺陷的钉住测试
//
// 现场（读码）：
//   - engine.go 的 `go func(){ defer decInflight; runIntent(...) }()`（人工消息直投）
//     与 goals.go 的 `go func(){ defer decInflight; startTaskEngine(t) }()`（bootstrap
//     目标拆解）都由裸 `go func` 直接起，栈上【没有 recover】——F151 只覆盖了
//     runTaskRoutine 起的那批（planner/worker/deadline coordinator）。二者驱动的
//     宿主回调完全相同（emitActivity→SSE、任务内落库、LLM 目标拆解），故仍是进程级致命。
//   - 前者的 `defer decInflight` 是普通 defer（不是 F151 的配对函数），panic 时
//     仍会执行,故它本身配平；真正的缺口是 panic 逃逸。（R103 §7-④ 的描述按此钉住。）
//   - failTaskAfterPanic 落 failed 只有一次尝试，失败仅记日志；循环已死而 started 仍
//     为 true ⇒ Run 只 Notify 不重建 ⇒ 任务卡 running（变砖）。
// =====================================================================

// r103PausedIntent 造一条 paused 意图，供人工消息直投路径（runDetachedIntent）使用。
func r103PausedIntent(t *testing.T, task *Task) int64 {
	t.Helper()
	iid, err := task.Store.AddNode(db.KindIntent,
		map[string]any{"summary": "r103 detached intent"}, 1, "paused", "human", nil)
	if err != nil {
		t.Fatal(err)
	}
	return iid
}

// TestR103DetachedIntentPanicKeepsProcessAndAdmissionAlive 覆盖 §7-①（detached 路径）
// 与 §7-④（准入配平）。
//
// 红（修前）：panic 从 runDetachedIntent 的裸 goroutine 逃出 → 未恢复的 goroutine
// panic → 整个测试进程死于 runtime（连 FAIL 都打不出来）。
// 绿：任务落 failed（终态诊断），进程/引擎继续可用，且 inflight 归零——否则
// waitTaskQuiescent 永不见 0，之后每次删除/归档都 409「仍有运行中的 Agent」。
func TestR103DetachedIntentPanicKeepsProcessAndAdmissionAlive(t *testing.T) {
	m := r101NewManager(t)
	task := r101NewTask(t, m, "r103 detached panic")
	iid := r103PausedIntent(t, task)

	e := r101Engine(t, m, nil, map[string]*agent.Worker{
		task.ID: r101Worker(t, m, &r101Provider{text: "r103 victim text"}),
	})
	defer e.StopTask(task.ID)

	var panicked atomic.Bool
	e.activitySpyForTest = func(a db.Activity) {
		if a.Kind == "result" && strings.Contains(a.Summary, "victim") {
			if panicked.CompareAndSwap(false, true) {
				panic("r103: 宿主回调在 runDetachedIntent 的 goroutine 上 panic 了")
			}
		}
	}
	defer func() { e.activitySpyForTest = nil }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	if err := e.runDetachedIntent(ctx, task, iid, "r103-req", "继续执行", ""); err != nil {
		t.Fatalf("runDetachedIntent 启动失败: %v", err)
	}

	// 修前：panic 逃出该 goroutine → 进程死，下面任何断言都执行不到。
	r101WaitFor(t, "任务落 failed", 30*time.Second, func() bool { return m.TaskStatus(task.ID) == "failed" })
	if !panicked.Load() {
		t.Fatal("注入点未命中：panic 根本没发生，本测试没有证明任何东西")
	}
	// 准入必须配平：panic 路径漏减会让任务永久无法删除（F151 同因缺陷）。
	r101WaitFor(t, "inflight 归零", 10*time.Second, func() bool { return e.inflightCount(task.ID) == 0 })
	if n := e.ActiveLLMCalls(task.ID); n != 0 {
		t.Fatalf("panic 后 ActiveLLMCalls 必须归零，得到 %d", n)
	}
	if e.IsDeleting(task.ID) {
		t.Fatal("panic 处理不得把任务留在删除屏障里")
	}
	// 引擎仍可用：本测试自身的清理（StopTask/DeleteTask）就是活证据。
}

// TestR103BootstrapGoroutinePanicIsContained 覆盖 §7-①（bootstrap 路径）。
//
// 生产里该 goroutine 由 startAdmittedTask(mode=bootstrap) 起；这里直接调同一个
// 函数（它自己 beginTaskOperation），保证被测的是生产调用形态。
//
// 红（修前）：panic 逃出裸 goroutine → 进程死于 runtime。
// 绿：任务落 failed、inflight 归零、进程存活；客户端调用者不得被 panic 波及。
func TestR103BootstrapGoroutinePanicIsContained(t *testing.T) {
	m := r101NewManager(t)
	task := r101NewTask(t, m, "r103 bootstrap panic")

	e := r101Engine(t, m, nil, map[string]*agent.Worker{
		task.ID: r101Worker(t, m, &r101Provider{text: "r103 bootstrap text"}),
	})
	defer e.StopTask(task.ID)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	s := &Server{ctx: ctx, m: m, engine: e}

	var panicked atomic.Bool
	e.activitySpyForTest = func(a db.Activity) {
		// startTaskEngine 的第一条活动：第 0 轮目标拆解。
		if a.Kind == "round" && strings.Contains(a.Summary, "目标拆解") {
			if panicked.CompareAndSwap(false, true) {
				panic("r103: 宿主回调在 startTaskEngine 的 goroutine 上 panic 了")
			}
		}
	}
	defer func() { e.activitySpyForTest = nil }()

	s.startAdmittedTask(task, "bootstrap") // 生产入口：起 goroutine，立即返回

	r101WaitFor(t, "任务落 failed", 30*time.Second, func() bool { return m.TaskStatus(task.ID) == "failed" })
	if !panicked.Load() {
		t.Fatal("注入点未命中：panic 根本没发生，本测试没有证明任何东西")
	}
	r101WaitFor(t, "inflight 归零", 10*time.Second, func() bool { return e.inflightCount(task.ID) == 0 })
}

// TestR103PanicTerminalWriteRetriesTransientDBFailure 覆盖 §7-③ 的候选 (b)：
// 「panic 后落 failed」这一步对【瞬时】故障做有界重试。
//
// 红（单次尝试 = 修前语义）：注入前两次失败后，任务停在 running（循环已死 ⇒ 变砖）。
// 绿：第三次成功 ⇒ 任务 failed。
// 另一个子用例钉住【失败也不谎报】：三次全失败时任务保持原状态，且诊断行明说
// 「写入 failed 同样失败」，不再出现「UI 显示 running 而没人知道循环已死」的静默态。
func TestR103PanicTerminalWriteRetriesTransientDBFailure(t *testing.T) {
	t.Run("瞬时故障后重试成功", func(t *testing.T) {
		m := r101NewManager(t)
		task := r101NewTask(t, m, "r103 retry transient")
		e := r101Engine(t, m, nil, nil)
		defer e.StopTask(task.ID)

		if err := e.m.SetTaskStatus(task.ID, "running"); err != nil {
			t.Fatal(err)
		}
		var calls atomic.Int64
		e.terminalStatusForTest = func(taskID, status string) (bool, error) {
			if calls.Add(1) <= 2 {
				return false, errors.New("r103 注入: 瞬时 DB 故障")
			}
			return e.m.SetTaskStatusGuarded(taskID, status)
		}
		defer func() { e.terminalStatusForTest = nil }()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r101SpawnLoop(e, ctx, task, func(context.Context) {
			panic("r103: 循环体 panic（落 failed 时 DB 瞬时故障）")
		})
		// 断言前必须等屏障把重试跑完（轮询而不是等 fn 返回：fn 的 defer 先于屏障执行）。
		r101WaitFor(t, "落 failed 写成功", 20*time.Second, func() bool { return m.TaskStatus(task.ID) == "failed" })

		if got := m.TaskStatus(task.ID); got != "failed" {
			t.Fatalf("重试后任务应落 failed，得到 %q（calls=%d）—— 停在 running 就是 R103 §7-③ 的变砖形态", got, calls.Load())
		}
		if n := calls.Load(); n != 3 {
			t.Fatalf("落 failed 应重试到第 3 次成功，实际调用 %d 次", n)
		}
	})

	t.Run("持续故障不谎报失败", func(t *testing.T) {
		m := r101NewManager(t)
		task := r101NewTask(t, m, "r103 retry exhausted")
		e := r101Engine(t, m, nil, nil)
		defer e.StopTask(task.ID)

		if err := e.m.SetTaskStatus(task.ID, "running"); err != nil {
			t.Fatal(err)
		}
		var calls atomic.Int64
		e.terminalStatusForTest = func(string, string) (bool, error) {
			calls.Add(1)
			return false, errors.New("r103 注入: DB 持续故障")
		}
		defer func() { e.terminalStatusForTest = nil }()

		// The barrier goroutine emits the diagnosis row AFTER the retry loop, so the
		// slice is mutex-guarded and the test waits for the row instead of racing it.
		var errMu sync.Mutex
		var errorsSeen []string
		e.activitySpyForTest = func(a db.Activity) {
			if a.IsError {
				errMu.Lock()
				errorsSeen = append(errorsSeen, a.Summary)
				errMu.Unlock()
			}
		}
		defer func() { e.activitySpyForTest = nil }()

		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		r101SpawnLoop(e, ctx, task, func(context.Context) {
			panic("r103: 循环体 panic（落 failed 持续失败）")
		})
		// 等诊断行落库（其间也覆盖了「重试已跑满 3 次」）。
		sawFailureRow := func() bool {
			errMu.Lock()
			defer errMu.Unlock()
			for _, s := range errorsSeen {
				if strings.Contains(s, "写入 failed 状态同样失败") {
					return true
				}
			}
			return false
		}
		r101WaitFor(t, "留下失败诊断行", 20*time.Second, sawFailureRow)

		if n := calls.Load(); n != 3 {
			t.Fatalf("重试次数应为 3（有界），实际 %d", n)
		}
		if got := m.TaskStatus(task.ID); got == "failed" {
			t.Fatal("写入全部失败时不得声称任务已 failed（那是谎报）")
		}
		if !sawFailureRow() {
			errMu.Lock()
			got := append([]string(nil), errorsSeen...)
			errMu.Unlock()
			t.Fatalf("必须留下「写入 failed 同样失败」的可见诊断行，实际活动: %v", got)
		}
	})
}

// TestR103DoNotRecoverAutomaticRestart 钉住 F151 的「刻意不做自动恢复」决定：
// barrier 之后 Run 不得重建循环（panic 循环风险），`started` 语义保持只有
// StopTask 才复位。R103 §7-③ 的候选 (a)（失败时 started.Delete 让 Run 重建）
// 因此【未被采纳】——这里把「不重建」变成断言，避免以后有人顺手加上。
func TestR103DoNotRecoverAutomaticRestart(t *testing.T) {
	m := r101NewManager(t)
	task := r101NewTask(t, m, "r103 no auto restart")
	if _, err := task.Store.AddIntent(map[string]any{"action": "r103 no-restart"}, 1, nil, "test"); err != nil {
		t.Fatal(err)
	}
	e := r101Engine(t, m, nil, map[string]*agent.Worker{
		task.ID: r101Worker(t, m, &r101Provider{text: "r103 no-restart text"}),
	})
	defer e.StopTask(task.ID)

	var panicked atomic.Bool
	e.activitySpyForTest = func(a db.Activity) {
		if a.Kind == "result" && strings.Contains(a.Summary, "no-restart") {
			if panicked.CompareAndSwap(false, true) {
				panic("r103: 循环 panic（钉住不自动重建）")
			}
		}
	}
	defer func() { e.activitySpyForTest = nil }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	e.Run(ctx, task) // 生产入口：起 planner + worker 循环
	r101WaitFor(t, "任务落 failed", 30*time.Second, func() bool { return m.TaskStatus(task.ID) == "failed" })
	if !panicked.Load() {
		t.Fatal("注入点未命中：panic 根本没发生")
	}
	// 终态任务:idempotent 标记仍在 ⇒ Run 只 Notify，绝不为已死循环重建 goroutine。
	if !e.Started(task.ID) {
		t.Fatal("barrier 之后 started 标记应保持置位（只有 StopTask 复位）——自动重建等于引入 panic 循环")
	}
	e.Run(ctx, task) // 再来一次也必须仍是 no-op
	time.Sleep(1500 * time.Millisecond)
	if got := m.TaskStatus(task.ID); got != "failed" {
		t.Fatalf("已判 failed 的任务不得被 Run 复活，得到 %q", got)
	}
	if n := e.inflightCount(task.ID); n != 0 {
		t.Fatalf("inflight 应为 0，得到 %d", n)
	}
}
