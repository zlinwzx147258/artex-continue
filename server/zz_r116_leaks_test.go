// R116 · 长时间运行下的定时器/goroutine/资源审计（红/绿判据）
//
// 本文件只钉住两处【新增】修复，都是 DB-free（NewEngine(nil) + &Task{}），不需要 PG：
//  1. clearTaskTimeoutState 必须一并清理 noLLMWarned（Engine 里唯一一个 StopTask
//     不回收、且没有别的删除点的 per-task key ⇒ 每个「解析不到 Planner/Worker 的
//     任务」会在进程生命周期内永久留下一个 sync.Map 条目）。
//  2. plannerLoop 在【终态】任务上不得再报「无可用 LLM(规划循环空转)」告警 ——
//     那条告警描述的是 running 任务停摆；终态任务的循环此时只是在等 StopTask 收尾。
//
// 未钉住的（R116 观测）：failTaskAfterPanic 缺 rt.cancel()、
// workerLoop 终态泊车、e.work 缺删除点 —— 都触及任务生命周期语义，按「不确定只报告」处理。
package server

import (
	"bytes"
	"context"
	"log"
	"sync"
	"testing"
	"time"
)

// R116-RED/GREEN 1: noLLMWarned 必须被 clearTaskTimeoutState 回收。
//
// 红（修前）：clearTaskTimeoutState 只删 settling/deadline/stamped/coordStarted，
// noLLMWarned 仍留在 map 里 ⇒ Load 返回 ok=true，断言失败。
// 绿（修后）：条目没了 ⇒ ok=false。
func TestR116NoLLMWarnedIsReclaimedByClearTaskTimeoutState(t *testing.T) {
	t.Parallel()

	e := NewEngine(nil)
	const taskID = "r116-latch"

	e.noLLMWarned.LoadOrStore(taskID, true)
	if _, ok := e.noLLMWarned.Load(taskID); !ok {
		t.Fatal("前置条件不成立: noLLMWarned 未置位")
	}

	e.clearTaskTimeoutState(taskID)

	if _, ok := e.noLLMWarned.Load(taskID); ok {
		t.Fatal("noLLMWarned 未被回收: 每个曾空转规划的任务都会永久留下一个条目（StopTask 也不删它）")
	}
}

// R116-RED/GREEN 2: 终态任务不得报「无可用 LLM」。
//
// 红（修前）：解析不到 planner 时无条件 LoadOrStore + 告警 ⇒ 终态任务也报。
// 绿（修后）：终态分支先判 isTerminalStatus，不再告警、也不再置位 latch。
func TestR116TerminalTaskDoesNotWarnNoLLM(t *testing.T) {
	// 注意: 本测试不能 t.Parallel()。它重定向【全局】log writer，并行子测试会互相
	// 抢 writer、把彼此的告警抓进自己的 buffer（R116 首跑即因此误判 failed/done）。
	cases := []struct {
		status      string
		wantWarning bool
	}{
		{"failed", false},  // panic 置 failed 后：循环仅为等 StopTask 而活着
		{"done", false},    // 目标达成后
		{"timeout", false}, // 任务级超时后
		{"running", true},  // 真的卡住：必须保留告警（修复不得误伤）
		{"queued", true},   // 同上
	}

	for _, tc := range cases {
		tc := tc
		t.Run(tc.status, func(t *testing.T) {
			// 不并行: 见上面的全局 log writer 说明。			// 捕获标准 logger 输出（plannerLoop 用 log.Printf 告警）。
			var buf bytes.Buffer
			var mu sync.Mutex
			prev := log.Writer()
			log.SetOutput(writerFunc(func(p []byte) (int, error) {
				mu.Lock()
				defer mu.Unlock()
				return buf.Write(p)
			}))
			defer log.SetOutput(prev)

			e := NewEngine(nil)
			// resolve == nil ⇒ snapshotFor 返回 (nil,nil) ⇒ 走「解析不到 planner」分支。
			task := &Task{ID: "r116-" + tc.status, Status: tc.status, notify: make(chan struct{}, 1)}
			task.notify <- struct{}{} // 立刻唤醒一轮

			ctx, cancel := context.WithCancel(context.Background())
			defer cancel()
			exited := make(chan struct{})
			go func() {
				defer close(exited)
				e.plannerLoop(ctx, task)
			}()

			// 等该轮走完（debounce 800ms + 余量）。
			time.Sleep(2500 * time.Millisecond)
			cancel()
			select {
			case <-exited:
			case <-time.After(5 * time.Second):
				t.Fatal("plannerLoop 未在 ctx 取消后退出（循环退出路径被破坏）")
			}

			mu.Lock()
			got := bytes.Contains(buf.Bytes(), []byte("无可用 LLM"))
			mu.Unlock()

			if got != tc.wantWarning {
				t.Fatalf("status=%s: 告警=%v, 期望=%v（stderr 片段: %q）", tc.status, got, tc.wantWarning, buf.String())
			}
			if _, latched := e.noLLMWarned.Load(task.ID); latched != tc.wantWarning {
				t.Fatalf("status=%s: latch=%v, 期望=%v", tc.status, latched, tc.wantWarning)
			}
		})
	}
}

type writerFunc func([]byte) (int, error)

func (f writerFunc) Write(p []byte) (int, error) { return f(p) }
