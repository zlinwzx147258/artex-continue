package server

import (
	"context"
	"iter"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// =====================================================================
// R101 · plannerLoop / workerLoop 没有 recover（本组主判据）
//
// 现场（读码 + 下方红证据）：
//   - plannerLoop(server/engine.go) 与 workerLoop(server/engine.go) 都由
//     runTaskRoutine 以 `go func(){ defer rt.wg.Done(); fn(rt.ctx) }()` 启动，
//     那是【它们自己新建的 goroutine】，栈上没有任何 recover —— 整个进程只有
//     StopTask 的 wg.Wait 在等它们。
//   - third_party/norma 全仓 0 处 recover()；harness 内唯一的多余 goroutine
//     （streamExec 的 `go e.run(t)`，正在执行宿主的工具/回调）同样没有。
//   - agent.guardPanic 只包 CoreTool.Call，够不到循环里其余一切：宿主 emit/
//     record 回调、活动落库、planner/worker 构造、harness 的工具调度与
//     Compactor 回调。
//
// 因此循环里任意一处 panic = 未恢复的 goroutine panic = Go 把它升级为
// **整进程致命错误**：不只这个任务死，进程内【所有并行任务】一起停摆。
// 这正是 R101 判定的 high 级缺陷。
//
// 注入点选宿主自己注册在循环 goroutine 上的回调（activitySpyForTest）——它由生产
// 代码 emitActivity 正常调用，不是测试专用分支。注入时机取『result』/『round』
// 活动：这两条由引擎与 captureRun 无条件发出，不受「模型只回一句文本、缓冲文本
// 因去重被丢弃」这类细节影响，注入是确定性的。
//   - 红（修前）：panic 逃出 workerLoop → 测试进程直接死于 runtime，连 FAIL 都打不出来；
//   - 绿（修后）：本任务被判 failed、活动流留下诊断、panic 栈进日志，且
//     【其它任务照常跑完】（见第二个测试）。
// =====================================================================

// r101Provider 是「跑一轮就正常结束」的假 LLM。用非流式路径让回合数可控：
// 一次 Complete = 一轮文本回答。text 用于在活动流里区分不同任务。
type r101Provider struct {
	text  string
	calls atomic.Int64
}

func (p *r101Provider) Complete(ctx context.Context, _ llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.calls.Add(1)
	if err := ctx.Err(); err != nil {
		return llm.Message{}, "", llm.Usage{}, err
	}
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock(p.text)}},
		"end_turn", llm.Usage{}, nil
}

func (p *r101Provider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{Type: llm.SETextDelta, Text: p.text}, nil)
		yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "end_turn"}, nil)
		yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
	}
}

// r101Engine 建一个引擎：worker（以及可选的 planner）都按任务解析，因此每个任务
// 可以拿到带不同文案的 provider，便于在活动流里区分谁是谁。
func r101Engine(t *testing.T, m *Manager, planner *agent.Planner, workers map[string]*agent.Worker) *Engine {
	t.Helper()
	e := NewEngine(m)
	e.SetAuthoritativeAgentResolver(func(tk *Task) (*agent.Planner, *agent.Worker) {
		return planner, workers[tk.ID]
	})
	return e
}

func r101Worker(t *testing.T, m *Manager, prov llm.Provider) *agent.Worker {
	t.Helper()
	w := agent.NewWorker(prov, "r101-model", m.dir, nil, 10000, 1)
	w.SetNonStreaming(func() bool { return true }) // 走 Complete，回合数可控
	return w
}

func r101NewTask(t *testing.T, m *Manager, name string) *Task {
	t.Helper()
	task, err := m.CreateTask(name, "r101 顶层 panic 兜底", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) })
	return task
}

// r101SpawnLoop 按生产路径起一条任务循环：registerTaskRoutines + runTaskRoutine
// （即被测的那层顶层兜底）。done 在循环函数返回（或因 panic 展开）时关闭。
func r101SpawnLoop(e *Engine, ctx context.Context, tk *Task, fn func(context.Context)) <-chan struct{} {
	e.deleteMu.RLock()
	rt := e.registerTaskRoutines(ctx, tk.ID, 1)
	e.deleteMu.RUnlock()
	done := make(chan struct{})
	runTaskRoutine(rt, func(loopCtx context.Context) {
		defer close(done)
		fn(loopCtx)
	})
	return done
}

func r101WaitFor(t *testing.T, what string, timeout time.Duration, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(25 * time.Millisecond)
	}
	t.Fatalf("等待超时: %s", what)
}

func r101NewManager(t *testing.T) *Manager {
	t.Helper()
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { _ = m.Close() })
	return m
}

// TestR101WorkerLoopPanicFailsTaskNotProcess 是缺陷主判据。
//
// 红：panic 从 workerLoop 逃出 → 未恢复的 goroutine panic → 进程死。
// 绿：任务落 failed（终态，不再空转领取）、进程与引擎继续可用、计数不残留。
func TestR101WorkerLoopPanicFailsTaskNotProcess(t *testing.T) {
	m := r101NewManager(t)
	task := r101NewTask(t, m, "r101 worker loop panic")
	if _, err := task.Store.AddIntent(map[string]any{"action": "r101 boom"}, 1, nil, "test"); err != nil {
		t.Fatal(err)
	}
	e := r101Engine(t, m, nil, map[string]*agent.Worker{task.ID: r101Worker(t, m, &r101Provider{text: "r101 victim text"})})
	defer e.StopTask(task.ID)

	// 宿主回调：在 worker 循环 goroutine 上、意图已领取并执行完之后抛 panic。
	var panicked atomic.Bool
	e.activitySpyForTest = func(a db.Activity) {
		if a.Kind == "result" && strings.Contains(a.Summary, "victim") {
			if panicked.CompareAndSwap(false, true) {
				panic("r101: 宿主回调在 worker 循环 goroutine 上 panic 了")
			}
		}
	}
	defer func() { e.activitySpyForTest = nil }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exited := r101SpawnLoop(e, ctx, task, func(loopCtx context.Context) {
		e.workerLoop(loopCtx, task, "work#1")
	})

	// 修前：panic 逃出循环 → 进程死于 runtime，本断言根本执行不到。
	// 修后：任务被判定为终态 failed。
	r101WaitFor(t, "任务落 failed", 30*time.Second, func() bool { return m.TaskStatus(task.ID) == "failed" })
	if !panicked.Load() {
		t.Fatal("注入点未命中：panic 根本没发生，本测试没有证明任何东西")
	}
	// 循环必须已退出 = 不重试同一份坏输入（无 panic 循环）。
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("panic 后 worker 循环仍在运行：修法引入了 panic 循环")
	}
	// 引擎必须仍然可用（进程没死、任务级状态没被污染）。
	if e.IsDeleting(task.ID) {
		t.Fatal("panic 处理不得把任务留在删除屏障里")
	}
	// panic 后不得残留在跑计数：ActiveLLMCalls>0 会被就绪/准入路径读成
	// 「这个任务还有活跃 LLM 调用」，进而影响排队与存活判定。
	if n := e.ActiveLLMCalls(task.ID); n != 0 {
		t.Fatalf("panic 后 ActiveLLMCalls 必须归零，得到 %d", n)
	}
	// 同理：inflight 泄漏会让 waitTaskQuiescent 永远看不到 0，之后每次删除都 409。
	if n := e.inflightCount(task.ID); n != 0 {
		t.Fatalf("panic 后 inflight 必须归零（否则任务永久无法删除），得到 %d", n)
	}
}

// TestR101LoopPanicKeepsOtherTasksRunning 钉住「爆炸半径 = 一个任务」。
//
// R101 之所以是 high：循环 goroutine 的 panic 会打死【整个进程】，所有并行任务
// 一起停摆。修法必须让受害任务进终态、其余任务照常跑完。
func TestR101LoopPanicKeepsOtherTasksRunning(t *testing.T) {
	m := r101NewManager(t)

	victim := r101NewTask(t, m, "r101 victim")
	if _, err := victim.Store.AddIntent(map[string]any{"action": "victim"}, 1, nil, "test"); err != nil {
		t.Fatal(err)
	}
	bystander := r101NewTask(t, m, "r101 bystander")
	bystanderIntent, err := bystander.Store.AddIntent(map[string]any{"action": "bystander"}, 1, nil, "test")
	if err != nil {
		t.Fatal(err)
	}

	e := r101Engine(t, m, nil, map[string]*agent.Worker{
		victim.ID:    r101Worker(t, m, &r101Provider{text: "r101 victim text"}),
		bystander.ID: r101Worker(t, m, &r101Provider{text: "r101 bystander text"}),
	})
	defer e.StopTask(victim.ID)
	defer e.StopTask(bystander.ID)

	// 只让 victim 的链路 panic：按任务文案区分，bystander 走同一条代码路径但不炸。
	var panicked atomic.Bool
	e.activitySpyForTest = func(a db.Activity) {
		if a.Kind == "result" && strings.Contains(a.Summary, "victim") {
			if panicked.CompareAndSwap(false, true) {
				panic("r101: victim 任务在循环 goroutine 上 panic 了")
			}
		}
	}
	defer func() { e.activitySpyForTest = nil }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	victimLoop := r101SpawnLoop(e, ctx, victim, func(loopCtx context.Context) {
		e.workerLoop(loopCtx, victim, "work#1")
	})
	bystanderLoop := r101SpawnLoop(e, ctx, bystander, func(loopCtx context.Context) {
		e.workerLoop(loopCtx, bystander, "work#1")
	})

	r101WaitFor(t, "victim 落 failed", 30*time.Second, func() bool { return m.TaskStatus(victim.ID) == "failed" })
	if !panicked.Load() {
		t.Fatal("注入点未命中：victim 的 panic 根本没发生")
	}
	// 关键判据：另一个任务在同一进程、同一引擎里把意图跑完并正常落 state=done。
	r101WaitFor(t, "bystander 意图跑完(done)", 30*time.Second, func() bool {
		return f107IntentState(t, bystander.Store, bystanderIntent) == "done"
	})
	// bystander 的循环不得随 victim 一起死。
	select {
	case <-bystanderLoop:
		t.Fatal("bystander 的 workerLoop 不应退出（爆炸半径必须止于 victim 任务）")
	default:
	}
	// victim 的循环必须已退出：不重试同一份坏输入。
	select {
	case <-victimLoop:
	case <-time.After(10 * time.Second):
		t.Fatal("victim 任务的循环在 panic 后应已退出（不得重试同一份输入）")
	}
	if got := m.TaskStatus(bystander.ID); got == "failed" {
		t.Fatalf("bystander 任务不应被判失败，得到 %q", got)
	}
}

// TestR101PlannerLoopPanicFailsTaskNotProcess 覆盖 planner 侧。
//
// R101 指出【两者】都缺 recover：plannerLoop 同样是 runTaskRoutine 起的独立
// goroutine，同样会调用宿主回调（emitActivity、活动落库）与 planner.Plan。
func TestR101PlannerLoopPanicFailsTaskNotProcess(t *testing.T) {
	m := r101NewManager(t)
	task := r101NewTask(t, m, "r101 planner loop panic")
	// 有 open 目标 → 不走 goalless 分支，planner 会真正发起一轮规划。
	if _, err := task.Store.AddGoal(map[string]any{"text": "r101 goal"}, "test"); err != nil {
		t.Fatal(err)
	}

	prov := &r101Provider{text: "r101 planner text"}
	planner := agent.NewPlanner(prov, "r101-model", m.dir, nil, 10000, 1)
	planner.SetNonStreaming(func() bool { return true })
	e := r101Engine(t, m, planner, nil)
	defer e.StopTask(task.ID)

	// 规划轮 marker（kind='round'）由 plannerLoop 自己无条件发出 —— 在这一刻
	// panic，就落在 planner 循环 goroutine 的规划轮里。
	var panicked atomic.Bool
	e.activitySpyForTest = func(a db.Activity) {
		if a.Kind == "round" {
			if panicked.CompareAndSwap(false, true) {
				panic("r101: 宿主回调在 planner 循环 goroutine 上 panic 了")
			}
		}
	}
	defer func() { e.activitySpyForTest = nil }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exited := r101SpawnLoop(e, ctx, task, func(loopCtx context.Context) {
		e.plannerLoop(loopCtx, task)
	})
	task.Notify() // kick 一轮规划

	r101WaitFor(t, "任务落 failed", 30*time.Second, func() bool { return m.TaskStatus(task.ID) == "failed" })
	if !panicked.Load() {
		t.Fatal("注入点未命中：planner 侧的 panic 根本没发生")
	}
	select {
	case <-exited:
	case <-time.After(10 * time.Second):
		t.Fatal("panic 后 planner 循环仍在运行：修法引入了 panic 循环")
	}
	if n := e.ActiveLLMCalls(task.ID); n != 0 {
		t.Fatalf("planner panic 后 ActiveLLMCalls 必须归零，得到 %d", n)
	}
	if n := e.inflightCount(task.ID); n != 0 {
		t.Fatalf("planner panic 后 inflight 必须归零，得到 %d", n)
	}
}
