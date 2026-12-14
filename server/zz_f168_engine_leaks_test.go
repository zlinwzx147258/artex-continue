// F168 · Engine 的 per-task map 泄漏根治（R116 只修了一半）
//
// 缺陷（R116 §6(a)/§6(b) 报了，但只修了一半）：
//
//	R116 把 noLLMWarned 接到了【终态回收】(clearTaskTimeoutState)，却始终没有给
//	StopTask 加同一个 Delete。而 StopTask 是任务生命周期的【唯一硬出口】——删除与
//	归档都走它。于是一个 running 任务在规划循环里置位 noLLMWarned 之后被删除/归档，
//	key 依然永久留下：R116 的修法只是把「每个曾空转规划的任务」缩小成「每个在运行
//	期间空转规划过、且从未落终态就被删掉的任务」，泄漏没有根治。
//
//	同一类问题的第二处是 e.work / e.steerBox：它们以【intentID】为键，StopTask 的
//	taskID 清单根本够不到；而 e.work 唯一的删除点 detachWork 在 runIntent 里是普通
//	语句（非 defer）⇒ Execute/宿主回调 panic 时跳过 detachWork，条目永久驻留。
//	（这正是 R116 §6(b) 只报告、未修的那条。）
//
// 修法（F168）：
//  1. StopTask 清理清单补 noLLMWarned.Delete(taskID)。
//  2. workExecution 记下 owner taskID；新增 forgetWork（单 intent）/ forgetTaskWork
//     （按 taskID 收全部），detachWork 与 runIntent 的 defer 都走 forgetWork。
//
// 本文件是红/绿判据，全部断言「置位 N 次 → 生命周期出口 → map 长度必须回到 0」。
package server

import (
	"context"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"testing"

	"github.com/Autumn-27/artex/agent"
	"github.com/Autumn-27/artex/db"
)

// f168SyncMapLen 统计 sync.Map 的条目数（读侧）。
func f168SyncMapLen(m *sync.Map) int {
	n := 0
	m.Range(func(any, any) bool { n++; return true })
	return n
}

// f168WorkLen / f168SteerLen 在读侧加锁统计两个以 intentID 为键的 map。
func f168WorkLen(e *Engine) int {
	e.workMu.Lock()
	defer e.workMu.Unlock()
	return len(e.work)
}

func f168SteerLen(e *Engine) int {
	e.steerMu.Lock()
	defer e.steerMu.Unlock()
	return len(e.steerBox)
}

// TestF168StopTaskReturnsEveryPerTaskMapToZero 是 F168 的主判据：
// 跑 N 个任务（每个任务都置位全部 per-task key + 注册一个 live work + 一条待投递纠偏）
// → 逐个 StopTask → 每个 map 的长度都必须从 N 回到 0。
//
// 红（R116 修法）：noLLMWarned 剩 N 条（StopTask 不删它）、e.work 剩 N 条、
// e.steerBox 剩 N 条（键是 intentID，taskID 清单够不到）。
// 绿：全部回到 0。
func TestF168StopTaskReturnsEveryPerTaskMapToZero(t *testing.T) {
	const n = 8
	e := NewEngine(nil)

	ids := make([]string, 0, n)
	for i := 0; i < n; i++ {
		taskID := fmt.Sprintf("f168-task-%d", i)
		intentID := int64(7000 + i)
		ids = append(ids, taskID)

		// 每个任务都置位一遍：诊断去重 latch、任务生命周期 map、以及 intent 键的两个 map。
		e.noLLMWarned.LoadOrStore(taskID, true)
		e.started.Store(taskID, true)
		e.touch(taskID)
		e.BeginLLMCall(taskID)
		e.markSettling(taskID)
		e.nextPlannerRound(taskID)
		e.beginTaskOperation(taskID)
		_, cancel := context.WithCancelCause(context.Background())
		e.registerWork(taskID, intentID, cancel)
		if err := e.SteerWork(intentID, "f168 纠偏"); err != nil {
			t.Fatalf("SteerWork(%d): %v", intentID, err)
		}
	}

	// 前置断言：确实攒了 N 条 —— 否则「回到 0」是空的。
	if got := f168SyncMapLen(&e.noLLMWarned); got != n {
		t.Fatalf("前置条件不成立: noLLMWarned=%d, 期望 %d", got, n)
	}
	if got := f168WorkLen(e); got != n {
		t.Fatalf("前置条件不成立: work=%d, 期望 %d", got, n)
	}
	if got := f168SteerLen(e); got != n {
		t.Fatalf("前置条件不成立: steerBox=%d, 期望 %d", got, n)
	}

	for _, taskID := range ids {
		e.StopTask(taskID)
	}

	// 主断言：每个 per-task map 必须回到 0。
	for _, tc := range []struct {
		name string
		got  int
	}{
		{"noLLMWarned", f168SyncMapLen(&e.noLLMWarned)},
		{"started", f168SyncMapLen(&e.started)},
		{"lastAct", f168SyncMapLen(&e.lastAct)},
		{"llmCalls", f168SyncMapLen(&e.llmCalls)},
		{"plannerRound", f168SyncMapLen(&e.plannerRound)},
		{"settling", f168SyncMapLen(&e.settling)},
		{"inflight", f168SyncMapLen(&e.inflight)},
		{"paused", f168SyncMapLen(&e.paused)},
		{"deleting", f168SyncMapLen(&e.deleting)},
		{"work", f168WorkLen(e)},
		{"steerBox", f168SteerLen(e)},
	} {
		if tc.got != 0 {
			t.Errorf("StopTask 后 %s 仍有 %d 条（期望 0）—— 该 key 在任务生命周期结束后永久驻留", tc.name, tc.got)
		}
	}
	// runtimes / execCtx / execCancel 是普通 map。
	e.runtimeMu.Lock()
	rtLen := len(e.runtimes)
	e.runtimeMu.Unlock()
	e.execMu.Lock()
	execLen := len(e.execCtx) + len(e.execCancel)
	e.execMu.Unlock()
	if rtLen != 0 || execLen != 0 {
		t.Errorf("StopTask 后 runtimes=%d execCancel/execCtx=%d（期望 0）", rtLen, execLen)
	}
}

// TestF168ForgetTaskWorkIsScopedToItsOwnTask 钉住按 taskID 回收的【边界】：
// 停掉 A 不得动 B 的 work / steerBox（误删会把别的任务的在跑意图变成不可控）。
func TestF168ForgetTaskWorkIsScopedToItsOwnTask(t *testing.T) {
	e := NewEngine(nil)
	_, cancelA := context.WithCancelCause(context.Background())
	_, cancelB := context.WithCancelCause(context.Background())
	e.registerWork("task-A", 11, cancelA)
	e.registerWork("task-A", 12, cancelA)
	e.registerWork("task-B", 21, cancelB)
	for _, iid := range []int64{11, 12, 21} {
		if err := e.SteerWork(iid, "f168 纠偏"); err != nil {
			t.Fatal(err)
		}
	}

	e.StopTask("task-A")

	if got := f168WorkLen(e); got != 1 {
		t.Fatalf("StopTask(task-A) 后 work=%d, 期望 1（只剩 task-B 的 #21）", got)
	}
	if got := f168SteerLen(e); got != 1 {
		t.Fatalf("StopTask(task-A) 后 steerBox=%d, 期望 1（只剩 task-B 的 #21）", got)
	}
	e.workMu.Lock()
	_, a11 := e.work[11]
	_, a12 := e.work[12]
	_, b21 := e.work[21]
	e.workMu.Unlock()
	if a11 || a12 {
		t.Fatal("task-A 的 work 句柄未被回收")
	}
	if !b21 {
		t.Fatal("task-B 的 work 句柄被误删（跨任务误伤）")
	}
	e.SteerWork(21, "still alive") // B 的意图仍可被纠偏 = 控制面没被破坏
}

// TestF168DetachWorkReleasesBothMapsAndStaysIdempotent 钉住「结束即释放」与幂等：
// detachWork（正常收场）与随后的 defer forgetWork（同一 intent）都不得 panic，
// 也不得删掉另一个 intent 的条目。
func TestF168DetachWorkReleasesBothMapsAndStaysIdempotent(t *testing.T) {
	e := NewEngine(nil)
	_, cancelOther := context.WithCancelCause(context.Background())
	e.registerWork("task-B", 21, cancelOther)
	if err := e.SteerWork(21, "别人的纠偏"); err != nil {
		t.Fatal(err)
	}

	_, cancel := context.WithCancelCause(context.Background())
	e.registerWork("task-A", 11, cancel)
	if err := e.SteerWork(11, "将被丢弃"); err != nil {
		t.Fatal(err)
	}

	action, complete := e.detachWork(11)
	if action != "" {
		t.Fatalf("无用户动作时 action=%q, 期望空", action)
	}
	if got := f168WorkLen(e); got != 1 {
		t.Fatalf("detachWork 后 work=%d, 期望 1", got)
	}
	if got := f168SteerLen(e); got != 1 {
		t.Fatalf("detachWork 后 steerBox=%d, 期望 1", got)
	}

	// 模拟 runIntent 的 defer（同一条 intent 再释放一次）：必须幂等、且不得误删他人。
	e.forgetWork(11)
	e.forgetWork(11)
	complete(nil) // 缓冲 1，不会阻塞

	e.workMu.Lock()
	_, a11 := e.work[11]
	_, b21 := e.work[21]
	e.workMu.Unlock()
	if a11 {
		t.Fatal("意图 11 的句柄未被释放")
	}
	if !b21 {
		t.Fatal("forgetWork(11) 误删了意图 21 的句柄")
	}
	if got := f168SteerLen(e); got != 1 {
		t.Fatalf("steerBox=%d, 期望 1（只丢弃意图 11 的纠偏）", got)
	}
}

// TestF168PanickedRunIntentReleasesWorkHandle 钉住 R116 §6(b) 只报告的那条：
// runIntent 中途 panic（宿主回调抛错）曾跳过 detachWork，而 e.work 以 intentID 为键
// ⇒ StopTask 也够不到 ⇒ 条目活到进程结束。
//
// 红（修前）：panic 后 e.work 仍留着该 intent（长度 1）。
// 绿（defer forgetWork）：panic 后为 0。
//
// 本测试自带的 recover 只是为了让「红」也能跑出断言结果，而不是把测试进程打死。
func TestF168PanickedRunIntentReleasesWorkHandle(t *testing.T) {
	m := r101NewManager(t)
	task := r101NewTask(t, m, "f168 panic work leak")
	iid, err := task.Store.AddIntent(map[string]any{"action": "f168 boom"}, 1, nil, "test")
	if err != nil {
		t.Fatal(err)
	}
	worker := r101Worker(t, m, &r101Provider{text: "f168 victim text"})
	e := r101Engine(t, m, nil, map[string]*agent.Worker{task.ID: worker})
	defer e.StopTask(task.ID)

	if ok, err := task.Store.ClaimIntent(iid, "work#1"); err != nil || !ok {
		t.Fatalf("ClaimIntent: ok=%v err=%v", ok, err)
	}
	node, err := task.Store.GetNode(iid)
	if err != nil {
		t.Fatal(err)
	}
	if node == nil {
		t.Fatal("意图节点不存在")
	}

	var panicked atomic.Bool
	e.activitySpyForTest = func(a db.Activity) {
		if a.Kind == "result" && strings.Contains(a.Summary, "victim") {
			if panicked.CompareAndSwap(false, true) {
				panic("f168: 宿主回调在 runIntent 的 goroutine 上 panic 了")
			}
		}
	}
	defer func() { e.activitySpyForTest = nil }()

	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	var wg sync.WaitGroup
	wg.Add(1)
	go func() {
		defer wg.Done()
		defer func() { _ = recover() }() // 红/绿都只关心句柄是否被释放
		e.runIntent(ctx, task, "work#1", worker, node, "f168-req", "")
	}()
	wg.Wait()

	if !panicked.Load() {
		t.Fatal("注入点未命中：panic 根本没发生，本测试没有证明任何东西")
	}
	if got := f168WorkLen(e); got != 0 {
		t.Errorf("runIntent panic 后 work=%d, 期望 0 —— 该 intent 的句柄会永久驻留（StopTask 也够不到它）", got)
	}
	if got := f168SteerLen(e); got != 0 {
		t.Errorf("runIntent panic 后 steerBox=%d, 期望 0", got)
	}
}
