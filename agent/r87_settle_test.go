package agent

// R87 · 收尾(wrap-up)阶段的墙钟预算丢失 —— 实证 + 特征化。
//
// harness 进入收尾时把 toolCtx 从「带 MaxDuration 的派生 ctx」换回父 ctx：
//
//	if l.beginSettlement(ReasonTimeout, &schemas) {
//	    l.toolCtx = l.ctx // wrap-up tools run live, bounded only by settleMaxTurns
//
// 注释里的「only bounded by settleMaxTurns」只在【模型回合边界】成立：settleTurn
// 只在一次工具调用返回之后才自增。若某个收尾工具永不返回，循环就永远卡在
// exec.finish 里，连 harness 的 maxLoopIterations 兜底都到不了（它在两次迭代之间检查）。
//
// 生产上也没有外层 ctx 兜底：worker/planner 的 ctx 来自 engine.execContextFor，
// 那只是一个 WithCancelCause（无 deadline）。engine 的 deadlineCoordinator 只在
// 【任务级超时】时才硬 cancel —— 而那正是触发收尾的那条路径（settleTask 先等
// in-flight 归零、90s 后才硬 cancel，见 settleDrainGrace）。
//
// ⚠️ 修复点位于 third_party/norma/harness/query.go（本轮 R87 被要求避开
// third_party/norma/**），故此处**只报告不改**：下面的 RED 用例保留为特征化断言。

import (
	"context"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
)

// r87BlockingTool blocks until its ctx is done, then reports interruption.
func r87BlockingTool() *r87ProbeTool {
	return &r87ProbeTool{name: "Probe", run: func(ctx context.Context, _ string) (actool.Result, error) {
		<-ctx.Done()
		return actool.Errorf("interrupted"), nil
	}}
}

// CONTROL — the main phase IS properly bounded: MaxDuration interrupts the
// in-flight tool and the run settles as `timeout`. This makes the finding below
// specific to the wrap-up phase rather than "tools are never bounded".
func TestR87MainPhaseHangingToolIsBounded(t *testing.T) {
	p := &r87FakeProvider{fn: func(_ int, _ context.Context, yield func(llm.StreamEvent, error) bool) {
		r87ToolCall("c1", "Probe", `{}`)(yield)
	}}
	opts := r87Opts(p, []actool.CoreTool{r87BlockingTool()})
	opts.MaxDuration = 150 * time.Millisecond
	opts.Settlement = nil // no wrap-up: isolate the main-phase bound

	done := make(chan harness.TerminalReason, 1)
	go func() {
		_, reason, _ := captureRun(context.Background(), opts, "go", nil)
		done <- reason
	}()
	select {
	case reason := <-done:
		if reason != harness.ReasonTimeout {
			t.Fatalf("main-phase interrupt finished with %q; want %q", reason, harness.ReasonTimeout)
		}
	case <-time.After(5 * time.Second):
		t.Fatal("main-phase hanging tool was not bounded by MaxDuration")
	}
}

// DEFECT (characterised, not asserted as correct) — once the wrap-up phase
// begins there is no wall-clock bound left on a hanging tool. The shipped
// behaviour is "the run never returns"; this test pins that fact so a future
// harness fix (a deadline on the wrap-up toolCtx, or checking it between
// settle turns) shows up as a failure here and has to be re-derived.
func TestR87SettlementPhaseHasNoWallClockBound(t *testing.T) {
	p := &r87FakeProvider{fn: func(_ int, _ context.Context, yield func(llm.StreamEvent, error) bool) {
		// Every turn — main phase and wrap-up phase alike — hangs inside the tool.
		r87ToolCall("c1", "Probe", `{}`)(yield)
	}}
	opts := r87Opts(p, []actool.CoreTool{r87BlockingTool()})
	opts.MaxDuration = 200 * time.Millisecond
	opts.Settlement = &harness.Settlement{Prompt: "R87-WRAPUP", MaxTurns: 3}

	done := make(chan struct{})
	go func() {
		_, _, _ = captureRun(context.Background(), opts, "go", nil)
		close(done)
	}()
	select {
	case <-done:
		t.Fatal("the wrap-up phase is now bounded — this defect is fixed; remove this " +
			"characterisation test and record the fix")
	case <-time.After(3 * time.Second):
		// Shipped behaviour: still blocked long after the 200ms wall-clock budget,
		// with no settlement turn able to advance.
	}
}

// R75 question, answered precisely: does the harness "mark every interrupted tool
// IsError=true"? It marks every tool that had NOT FINISHED when the boundary was
// reached. A tool that completed before the interrupt keeps its own IsError, so
// the claim is true for genuinely interrupted calls and false as a blanket
// statement about every call in an interrupted turn.
func TestR87InterruptMarksOnlyUnfinishedToolsAsError(t *testing.T) {
	// fast finishes immediately and successfully; slow never returns.
	fast := &r87ProbeTool{name: "Fast", run: func(context.Context, string) (actool.Result, error) {
		return actool.Text("fast ok"), nil
	}}
	slow := r87BlockingTool()
	slow.name = "Slow"

	p := &r87FakeProvider{fn: func(_ int, _ context.Context, yield func(llm.StreamEvent, error) bool) {
		// One turn emitting both calls: Fast completes, Slow hangs.
		yield(llm.StreamEvent{Type: llm.SEToolUseStart, ToolID: "cFast", ToolName: "Fast"}, nil)
		yield(llm.StreamEvent{Type: llm.SEToolInputJSON, Text: `{}`}, nil)
		yield(llm.StreamEvent{Type: llm.SEToolUseStart, ToolID: "cSlow", ToolName: "Slow"}, nil)
		yield(llm.StreamEvent{Type: llm.SEToolInputJSON, Text: `{}`}, nil)
		yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "tool_use"}, nil)
		yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
	}}
	opts := r87Opts(p, []actool.CoreTool{fast, slow})
	opts.MaxDuration = 250 * time.Millisecond
	opts.Settlement = nil // no wrap-up retry; we want the interrupted turn itself

	got := map[string]bool{}
	_, _, _ = captureRun(context.Background(), opts, "go", func(a db.Activity) {
		if a.Kind == "tool_result" {
			got[a.Tool] = a.IsError
		}
	})
	if err, ok := got["Fast"]; !ok || err {
		t.Fatalf("Fast completed successfully but was recorded IsError=%v; only UNFINISHED calls may be "+
			"marked errored (this is R75's question)", err)
	}
	if err, ok := got["Slow"]; !ok || !err {
		t.Fatalf("Slow never returned but was recorded IsError=%v; an interrupted call must be IsError=true", err)
	}
}
