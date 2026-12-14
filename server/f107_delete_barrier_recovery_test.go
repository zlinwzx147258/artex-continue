package server

import (
	"context"
	"errors"
	"iter"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// =====================================================================
// F107 · 删除屏障把 worker 循环「静默变砖」（F104 实测确认，本组独立复现）
//
// 机制（读码 + 本文件复现）：
//   - Run 用 started[taskID] 做幂等：已置位就只 t.Notify()，不再起循环。
//   - workerLoop 的两处守卫 `if e.IsDeleting(t.ID) { return }` 与
//     `if !e.beginTaskOperation(t.ID) { return }` 是【永久 return】(它们直接位于
//     for{} 里，不像 plannerLoop 的同类守卫在 runRound 闭包内、只结束本轮)。
//   - BeginDelete 先 deleting.Store 再 paused.Store，而 workerLoop 的
//     IsPaused / IsDeleting 是两次独立的 sync.Map 读：夹在两次读之间的屏障正好
//     构成「paused 读到旧值 false、deleting 读到 true」的窗口 → 循环永久退出。
//   - 删除一旦失败(409「任务仍有运行中的 Agent」/归档失败)，AbortDelete 解除屏障、
//     任务继续 running，但 started 仍置位 → 之后任何 Run 都只 Notify、不重启循环
//     → worker 永久缺失：planner 照常产意图，没人领取，任务卡死且【无自愈路径】。
//
// 本文件把「纳秒级竞态窗口」变成确定性输入（见 f107EnterBarrierWindow），
// 从而不依赖撞运气复现。断言的是行为，不是日志文本。
// =====================================================================

// f107Provider 是本测试专用的假 LLM：Complete 阻塞到 ctx 结束，把「被调用过」投进
// calls。这样一次 worker run 会停在「意图已领取(running)、正在等 LLM」这一刻，测试
// 可以稳定地观察「循环还在不在」而不依赖真实 provider 的回合数/工具循环。
type f107Provider struct{ calls chan struct{} }

func (p *f107Provider) Complete(ctx context.Context, _ llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	select {
	case p.calls <- struct{}{}:
	default:
	}
	<-ctx.Done()
	return llm.Message{}, "", llm.Usage{}, ctx.Err()
}

func (p *f107Provider) Stream(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{}, errors.New("f107: 本测试只用非流式路径"))
	}
}

// f107EnterBarrierWindow 把 worker 循环真实撞上的那个窗口状态落成确定性输入：
// BeginDelete 走完（屏障已装），但把 BeginDelete 自己加的那次临时 paused 撤掉 ——
// 这正是「IsPaused 的读发生在屏障之前、IsDeleting 的读发生在屏障之后」时循环看到的
// 状态。用一个空 task 指针即可，不需要 DB。
func f107EnterBarrierWindow(e *Engine, taskID string) {
	if !e.BeginDelete(taskID) {
		panic("f107: BeginDelete 应当成功: " + taskID)
	}
	e.paused.Delete(taskID)
}

// f107WaitState 轮询等待意图落到 want（或在 timeout 内返回最后一次观察到的状态）。
func f107IntentState(t *testing.T, store *db.ExplorationStore, intentID int64) string {
	t.Helper()
	n, err := store.GetNode(intentID)
	if err != nil {
		t.Fatalf("读取意图 #%d 失败: %v", intentID, err)
	}
	if n == nil {
		return "<nil>"
	}
	return n.State
}

func f107NewEngineWithWorker(t *testing.T, m *Manager, prov llm.Provider) (*Engine, *agent.Worker) {
	t.Helper()
	worker := agent.NewWorker(prov, "f107-model", m.dir, nil, 10000, 1)
	worker.SetNonStreaming(func() bool { return true }) // 走 Complete：阻塞点可控
	e := NewEngine(m)
	e.SetAuthoritativeAgentResolver(func(*Task) (*agent.Planner, *agent.Worker) { return nil, worker })
	return e, worker
}

// TestF107DeleteBarrierMustNotKillWorkerLoop 是缺陷主判据。
//
// 红（修前）：循环在屏障下【永久 return】—— exited 在屏障还在时就关闭，之后删除被
// 取消、任务回到 running，也没有任何 goroutine 会再领取意图 → 任务静默变砖。
// 绿（修后）：屏障只是「不领活」，循环泊车等待；删除取消后同一个循环继续领取意图。
//
// 同时钉住「不破坏删除语义」：屏障期间新加的可领意图必须【保持 open】(没人领取)，
// 否则屏障就白装了。
func TestF107DeleteBarrierMustNotKillWorkerLoop(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()
	task, err := m.CreateTask("f107 delete barrier", "worker 循环不得被删除屏障杀死", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}

	prov := &f107Provider{calls: make(chan struct{}, 8)}
	e, _ := f107NewEngineWithWorker(t, m, prov)
	defer e.StopTask(task.ID)
	defer func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) }()

	// 进入竞态窗口：删除屏障已装、worker 的 IsPaused 读到的还是旧值。
	f107EnterBarrierWindow(e, task.ID)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		e.workerLoop(ctx, task, "work#1")
	}()

	// 屏障期间加入一条【可领取】的意图：它必须保持 open —— 屏障的意义所在。
	intentID, err := task.Store.AddIntent(map[string]any{"action": "f107 barrier"}, 1, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	time.Sleep(700 * time.Millisecond)

	select {
	case <-exited:
		t.Fatalf("workerLoop 在删除屏障下【永久返回】了：删除一旦取消(409/归档失败)，started 仍置位 → Run 只 Notify 不重启循环，"+
			"任务将带着 running 状态静默卡死且无自愈路径 (task=%s, intent=#%d)", task.ID, intentID)
	default:
	}
	if got := f107IntentState(t, task.Store, intentID); got != "open" {
		t.Fatalf("删除屏障期间意图不该被领取: state=%s, want open", got)
	}

	// 删除被取消(409 分支)：AbortDelete 解除屏障并唤醒。
	e.AbortDelete(task.ID, false)

	deadline := time.Now().Add(10 * time.Second)
	for {
		if got := f107IntentState(t, task.Store, intentID); got != "open" {
			break // 循环活着并领取了意图
		}
		if time.Now().After(deadline) {
			t.Fatalf("删除取消后 10s 内没有循环领取意图 #%d：该 worker 循环已死，任务无自愈路径(still open)", intentID)
		}
		time.Sleep(50 * time.Millisecond)
	}

	// 关机路径(StopTask/根 ctx 取消)必须仍能让循环退出，否则就是 goroutine 泄漏。
	cancel()
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("ctx 取消后 workerLoop 没有退出：修法引入了无法回收的 goroutine")
	}
}

// TestF107BarrierSkipsPlanningRoundWithoutKillingPlannerLoop 是 F104 判定的订正证据。
//
// F104 称 903 行的 beginTaskOperation 守卫会让 plannerLoop「永久返回」。实际上该
// 守卫位于 runRound 闭包内，return 只结束【本轮】，for{} 继续等下一次唤醒。本测试钉住
// 这一点：屏障装上时那一轮被跳过(没有规划轮 marker)，屏障解除后同一个循环立刻恢复规划。
// 因此真正会静默变砖的只有 workerLoop，planner 只是空转 —— 症状是「有规划、无人干活」。
func TestF107BarrierSkipsPlanningRoundWithoutKillingPlannerLoop(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()
	task, err := m.CreateTask("f107 planner barrier", "planner 不得被屏障杀死", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) }()

	// 有 open 目标 → 不会走 goalless 分支；有 worker → snapshotFor 返回非 nil。
	if _, err := task.Store.AddGoal(map[string]any{"text": "f107 planner goal"}, "test"); err != nil {
		t.Fatal(err)
	}
	prov := &f107Provider{calls: make(chan struct{}, 8)}
	e, worker := f107NewEngineWithWorker(t, m, prov)
	planner := agent.NewPlanner(prov, "f107-model", m.dir, nil, 10000, 1)
	planner.SetNonStreaming(func() bool { return true })
	e.SetAuthoritativeAgentResolver(func(*Task) (*agent.Planner, *agent.Worker) { return planner, worker })

	rounds := make(chan string, 16)
	e.activitySpyForTest = func(a db.Activity) {
		if a.Kind == "round" {
			select {
			case rounds <- a.Summary:
			default:
			}
		}
	}

	f107EnterBarrierWindow(e, task.ID)

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	exited := make(chan struct{})
	go func() {
		defer close(exited)
		e.plannerLoop(ctx, task)
	}()

	// 屏障期间唤醒：本轮必须被丢弃(不得发出规划轮 marker)。
	task.Notify()
	select {
	case got := <-rounds:
		t.Fatalf("删除屏障期间不该产生规划轮: %q", got)
	case <-time.After(2 * time.Second):
	}
	select {
	case <-exited:
		t.Fatal("plannerLoop 在删除屏障下退出了（F104 的判定在此不成立）")
	default:
	}

	// 删除取消 → 同一个循环必须恢复规划。
	e.AbortDelete(task.ID, false)
	task.Notify()
	select {
	case <-rounds:
	case <-time.After(15 * time.Second):
		t.Fatal("删除取消后 plannerLoop 没有恢复规划：屏障确实把它杀死了")
	}

	cancel()
	select {
	case <-exited:
	case <-time.After(5 * time.Second):
		t.Fatal("ctx 取消后 plannerLoop 没有退出")
	}
	e.activitySpyForTest = nil
}
