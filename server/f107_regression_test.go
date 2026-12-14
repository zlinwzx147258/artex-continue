package server

import (
	"context"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/agent"
)

// =====================================================================
// F107 · 回归：修「删除屏障杀死 worker 循环」不得改变任何别的语义
//
// 逐条对应任务约束：
//   R1 正常任务不受影响:无屏障时循环照常领取意图。
//   R2 不引入重复循环:Run 的 started 幂等 + 泊车后重跑 Run,planner/worker 循环数
//      必须各自恒为 1/clientN（重复即双倍消耗 LLM）。
//   R3 删除中的任务仍正确停止:屏障期间意图保持 open(屏障的目的不能丢)。
//   R4 终态任务仍不领活(原守卫保持)。
//   R5 超时收尾(settling)仍不领活,且收尾结束后能恢复 —— 与删除屏障同一套泊车语义。
//   R6 删除屏障撤销后循环自动恢复(自愈路径),不需要重跑 Run、不需要重启进程。
// =====================================================================

// f107LoopCount 统计当前 goroutine 里包含给定函数帧的数量,用来证明「循环没有被
// 杀掉」与「没有出现重复循环」。比 Goroutine 总数更稳:不受 DB 池/后台 goroutine 波动影响。
func f107LoopCount(frame string) int {
	buf := make([]byte, 1<<22)
	n := runtime.Stack(buf, true)
	count := 0
	for _, line := range strings.Split(string(buf[:n]), "\n") {
		if strings.Contains(line, frame) {
			count++
		}
	}
	return count
}

func TestF107RegressionLoopsUnaffected(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()

	prov := &f107Provider{calls: make(chan struct{}, 8)}
	e := NewEngine(m)
	worker := agent.NewWorker(prov, "f107-model", m.dir, nil, 10000, 1)
	worker.SetNonStreaming(func() bool { return true })
	e.SetAuthoritativeAgentResolver(func(*Task) (*agent.Planner, *agent.Worker) { return nil, worker })

	newTask := func(name string) *Task {
		t.Helper()
		task, err := m.CreateTask(name, "f107 regression", nil, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) })
		return task
	}
	addIntent := func(task *Task, label string) int64 {
		t.Helper()
		id, err := task.Store.AddIntent(map[string]any{"action": label}, 1, nil, "test")
		if err != nil {
			t.Fatal(err)
		}
		return id
	}
	waitClaimed := func(task *Task, intentID int64, timeout time.Duration) bool {
		deadline := time.Now().Add(timeout)
		for time.Now().Before(deadline) {
			if f107IntentState(t, task.Store, intentID) != "open" {
				return true
			}
			time.Sleep(50 * time.Millisecond)
		}
		return false
	}

	// R1: 无屏障 → 正常领取。
	t.Run("R1_normal_task_claims", func(t *testing.T) {
		task := newTask("f107 R1")
		intentID := addIntent(task, "r1")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		exited := make(chan struct{})
		go func() { defer close(exited); e.workerLoop(ctx, task, "work#1") }()
		if !waitClaimed(task, intentID, 20*time.Second) {
			t.Fatalf("无屏障时 worker 循环没有领取意图 #%d（回归：正常路径被修坏了）", intentID)
		}
		cancel()
		select {
		case <-exited:
		case <-time.After(5 * time.Second):
			t.Fatal("ctx 取消后循环没退出")
		}
		e.StopTask(task.ID)
	})

	// R3 + R6: 屏障期间不领活；屏障撤销后同一个循环自愈。
	t.Run("R3_R6_barrier_holds_then_recovers", func(t *testing.T) {
		task := newTask("f107 R3R6")
		f107EnterBarrierWindow(e, task.ID)
		intentID := addIntent(task, "r3")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		exited := make(chan struct{})
		go func() { defer close(exited); e.workerLoop(ctx, task, "work#1") }()

		time.Sleep(1500 * time.Millisecond)
		select {
		case <-exited:
			t.Fatal("屏障期间循环退出了")
		default:
		}
		if got := f107IntentState(t, task.Store, intentID); got != "open" {
			t.Fatalf("删除中的任务仍在领取意图: state=%s（屏障语义被破坏）", got)
		}
		e.AbortDelete(task.ID, false)
		if !waitClaimed(task, intentID, 20*time.Second) {
			t.Fatal("屏障撤销后没有自愈（未领取意图）")
		}
		cancel()
		<-exited
		e.StopTask(task.ID)
	})

	// R4: 终态任务不领活（原守卫必须保持）。
	t.Run("R4_terminal_task_does_not_claim", func(t *testing.T) {
		task := newTask("f107 R4")
		if err := m.SetTaskStatus(task.ID, "done"); err != nil {
			t.Fatal(err)
		}
		intentID := addIntent(task, "r4")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		exited := make(chan struct{})
		go func() { defer close(exited); e.workerLoop(ctx, task, "work#1") }()
		time.Sleep(2500 * time.Millisecond)
		if got := f107IntentState(t, task.Store, intentID); got != "open" {
			t.Fatalf("终态任务领取了新意图: state=%s", got)
		}
		select {
		case <-exited:
			t.Fatal("终态任务不该让循环退出（原有行为是泊车）")
		default:
		}
		cancel()
		<-exited
		e.StopTask(task.ID)
	})

	// R5: settling（任务级超时收尾）不领活，收尾结束后恢复。
	t.Run("R5_settling_holds_then_recovers", func(t *testing.T) {
		task := newTask("f107 R5")
		if !e.markSettling(task.ID) {
			t.Fatal("markSettling 首次调用应为 true")
		}
		intentID := addIntent(task, "r5")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		exited := make(chan struct{})
		go func() { defer close(exited); e.workerLoop(ctx, task, "work#1") }()
		time.Sleep(1500 * time.Millisecond)
		if got := f107IntentState(t, task.Store, intentID); got != "open" {
			t.Fatalf("收尾中的任务领取了新意图: state=%s", got)
		}
		e.settling.Delete(task.ID)
		if !waitClaimed(task, intentID, 20*time.Second) {
			t.Fatal("收尾结束后没有恢复领取（settling 被改成永久停摆了）")
		}
		cancel()
		<-exited
		e.StopTask(task.ID)
	})

	// R2: Run 幂等 + 屏障往返后循环数不翻倍。这是「不引入重复 planner goroutine」
	// 的直接证据:重复循环会双倍消耗 LLM,是本次修法最容易踩的坑(把 return 改成
	// continue 若顺手在别处又起一套循环)。
	t.Run("R2_no_duplicate_loops_across_run_and_barrier", func(t *testing.T) {
		task := newTask("f107 R2")
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()

		beforeWorker := f107LoopCount("server.(*Engine).workerLoop(")
		beforePlanner := f107LoopCount("server.(*Engine).plannerLoop(")

		e.Run(ctx, task)
		deadline := time.Now().Add(10 * time.Second)
		for f107LoopCount("server.(*Engine).workerLoop(") == beforeWorker && time.Now().Before(deadline) {
			time.Sleep(50 * time.Millisecond)
		}
		firstWorker := f107LoopCount("server.(*Engine).workerLoop(")
		firstPlanner := f107LoopCount("server.(*Engine).plannerLoop(")
		// Run 起 1 个 planner + m.Workers() 个 worker 循环(工作者数量由设置决定,
		// 默认 3)。断言「恰好这一组」,而不是硬编码 1 个 worker。
		wantWorkers := m.Workers()
		if firstWorker != beforeWorker+wantWorkers || firstPlanner != beforePlanner+1 {
			t.Fatalf("Run 应恰好起 1 组循环(1 planner + %d worker): worker %d→%d, planner %d→%d",
				wantWorkers, beforeWorker, firstWorker, beforePlanner, firstPlanner)
		}

		// 重复 Run（含屏障往返之后）不得再加循环。
		e.Run(ctx, task)
		f107EnterBarrierWindow(e, task.ID)
		time.Sleep(1200 * time.Millisecond) // 让泊车分支真正执行过
		e.AbortDelete(task.ID, false)
		e.Run(ctx, task)
		time.Sleep(1200 * time.Millisecond)
		if got := f107LoopCount("server.(*Engine).workerLoop("); got != firstWorker {
			t.Fatalf("屏障往返/重复 Run 后 worker 循环数变化: %d → %d（重复循环会双倍消耗 LLM）", firstWorker, got)
		}
		if got := f107LoopCount("server.(*Engine).plannerLoop("); got != firstPlanner {
			t.Fatalf("屏障往返/重复 Run 后 planner 循环数变化: %d → %d", firstPlanner, got)
		}
		cancel()
		waitGone := time.Now().Add(10 * time.Second)
		for f107LoopCount("server.(*Engine).workerLoop(") != beforeWorker && time.Now().Before(waitGone) {
			time.Sleep(50 * time.Millisecond)
		}
		if got := f107LoopCount("server.(*Engine).workerLoop("); got != beforeWorker {
			t.Fatalf("ctx 取消后 worker 循环没有全部回收: %d（goroutine 泄漏）", got)
		}
		e.StopTask(task.ID)
	})
}
