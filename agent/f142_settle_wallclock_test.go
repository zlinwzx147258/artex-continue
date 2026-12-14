package agent

import (
	"context"
	"testing"
	"time"

	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
)

// F142 · end-to-end proof at the layer R87 measured (agentcore → harness).
//
// R87's TestR87SettlementPhaseHasNoWallClockBound pins the SHIPPED defect: the run
// never returns once a wrap-up tool hangs. That test is deliberately left untouched
// (it is another group's characterisation) — and it keeps passing after this fix,
// because it waits only 3s while the shipped default grace is 90s, so it can no
// longer distinguish "bounded by a large grace" from "never returns".
//
// This file closes that gap from the outside: it runs R87's exact repro shape with
// an explicit wrap-up grace, so the bound is observable in milliseconds, and it
// asserts the run RETURNS (R87's RED behaviour was: never returns).

// r87HangTool replays R87's blocking probe: block until ctx is done, then report
// interruption. It never returns on its own.
func f142AgentHangTool() *r87ProbeTool {
	return &r87ProbeTool{name: "Probe", run: func(ctx context.Context, _ string) (actool.Result, error) {
		<-ctx.Done()
		return actool.Errorf("interrupted"), nil
	}}
}

// f142AgentHangProvider hangs inside the tool on every turn (main + wrap-up).
func f142AgentHangProvider() *r87FakeProvider {
	return &r87FakeProvider{fn: func(_ int, _ context.Context, yield func(llm.StreamEvent, error) bool) {
		r87ToolCall("c1", "Probe", `{}`)(yield)
	}}
}

// GREEN (end-to-end): with a wrap-up grace configured, the hung settlement tool is
// cut and the run returns. Before the fix this never returned (R87 RED).
func TestF142AgentRunReturnsWhenWrapUpToolHangs(t *testing.T) {
	opts := r87Opts(f142AgentHangProvider(), []actool.CoreTool{f142AgentHangTool()})
	opts.MaxDuration = 200 * time.Millisecond
	opts.MaxTurns = 6
	opts.Settlement = &harness.Settlement{Prompt: "F142-WRAPUP", MaxTurns: 3, GraceBudget: 150 * time.Millisecond}

	type result struct {
		reason harness.TerminalReason
		err    error
	}
	done := make(chan result, 1)
	go func() {
		_, reason, err := captureRun(context.Background(), opts, "go", nil)
		done <- result{reason, err}
	}()

	select {
	case got := <-done:
		// Wrap-up is a checkpoint, so the run keeps the reason it settled for
		// (the MaxDuration tool interrupt → timeout), not completed/aborted_tools.
		if got.reason != harness.ReasonTimeout {
			t.Fatalf("reason=%v (err=%v); want %v", got.reason, got.err, harness.ReasonTimeout)
		}
	case <-time.After(10 * time.Second):
		t.Fatal("run never returned although a wrap-up grace was configured — R87 regression")
	}
}

// The grace must not cut a healthy wrap-up: with a generous grace the wrap-up turn
// still runs to its natural stop and its answer is delivered as the run's text.
func TestF142AgentHealthyWrapUpStillDeliversAnswer(t *testing.T) {
	p := &r87FakeProvider{fn: func(n int, _ context.Context, yield func(llm.StreamEvent, error) bool) {
		if n == 1 {
			r87ToolCall("c1", "Probe", `{}`)(yield) // main phase: one tool turn
			return
		}
		// wrap-up turn: natural stop carrying the final answer
		yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "F142_FINAL_ANSWER"}, nil)
		yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "end_turn"}, nil)
		yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
	}}
	fast := &r87ProbeTool{name: "Probe", run: func(context.Context, string) (actool.Result, error) {
		return actool.Text("ok"), nil
	}}
	opts := r87Opts(p, []actool.CoreTool{fast})
	opts.MaxTurns = 1 // 1 tool-turn → wrap-up
	opts.Settlement = &harness.Settlement{Prompt: "F142-WRAPUP", MaxTurns: 2, GraceBudget: 30 * time.Second}

	text, reason, err := captureRun(context.Background(), opts, "go", nil)
	if err != nil {
		t.Fatalf("healthy run errored: %v", err)
	}
	if reason != harness.ReasonMaxTurns {
		t.Fatalf("reason=%v; want %v (wrap-up keeps the settling reason)", reason, harness.ReasonMaxTurns)
	}
	if text != "F142_FINAL_ANSWER" {
		t.Fatalf("run text=%q; a healthy wrap-up must still deliver its final answer", text)
	}
}
