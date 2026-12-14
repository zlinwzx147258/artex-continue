package agent

// R87 · "0 = 不限" 的预算在 agent 层到底留下什么兜底？
//
// agents 表 schema 的 max_turns 默认 0（=不限），seed 也不写它；planner/mainagent
// 不接 SetRunTimeout（server/task_llm.go 只给 worker 接 SetRunTimeout）。于是默认
// 配置下 planner 与 mainagent 的 MaxTurns=0、MaxDuration=0。本文件量出这种情况下
// 真正生效的兜底，以及它在挂住时是否还有用。

import (
	"context"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
)

// A model that calls the same tool on every turn, with NO turn and NO wall-clock
// budget — exactly the planner/mainagent default. Assertion: nothing stops it
// early. The only backstop is the harness's maxLoopIterations (=10000), which is
// far beyond any real run's turn budget and only fires between iterations.
func TestR87NoBudgetRunKeepsLooping(t *testing.T) {
	probe := &r87ProbeTool{name: "Probe"}
	var calls int32
	p := &r87FakeProvider{fn: func(_ int, _ context.Context, yield func(llm.StreamEvent, error) bool) {
		atomic.AddInt32(&calls, 1)
		r87ToolCall("c1", "Probe", `{}`)(yield)
	}}
	ctx, cancel := context.WithCancel(context.Background())
	opts := r87Opts(p, []actool.CoreTool{probe})
	opts.MaxTurns = 0     // "unlimited" — the schema default
	opts.MaxDuration = 0  // "unlimited"
	opts.Settlement = nil // isolate the backstop

	done := make(chan struct{})
	go func() {
		_, _, _ = captureRun(ctx, opts, "go", nil)
		close(done)
	}()
	time.Sleep(3 * time.Second)
	n := atomic.LoadInt32(&calls)
	if n < 50 {
		t.Fatalf("only %d model calls in 3s; the fixture is not exercising a looping run", n)
	}
	select {
	case <-done:
		t.Fatalf("an unbudgeted looping run finished on its own after %d calls; "+
			"expected it to keep going until cancelled or until maxLoopIterations", n)
	default:
	}
	t.Logf("RESULT: unbudgeted run made %d tool turns in 3s and was still running; "+
		"it is stopped only by ctx cancellation or the 10000-iteration backstop", n)
	cancel()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("run did not stop after its context was cancelled")
	}
}

// The same shape WITH a budget: the budget is what actually bounds a normal run,
// so MaxTurns is the operative control and a missing one is what leaves a run
// effectively unbounded.
func TestR87ExplicitTurnBudgetBoundsImmediately(t *testing.T) {
	probe := &r87ProbeTool{name: "Probe"}
	var calls int32
	p := &r87FakeProvider{fn: func(_ int, _ context.Context, yield func(llm.StreamEvent, error) bool) {
		atomic.AddInt32(&calls, 1)
		r87ToolCall("c1", "Probe", `{}`)(yield)
	}}
	opts := r87Opts(p, []actool.CoreTool{probe})
	opts.MaxTurns = 4
	opts.Settlement = nil

	_, reason, _ := captureRun(context.Background(), opts, "go", nil)
	if reason != harness.ReasonMaxTurns {
		t.Fatalf("reason=%q want %q", reason, harness.ReasonMaxTurns)
	}
	if n := atomic.LoadInt32(&calls); n != 4 {
		t.Fatalf("model calls=%d; want 4 (=MaxTurns)", n)
	}
}
