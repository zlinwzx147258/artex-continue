package agent

// R87 · agent 层故障注入实证（假 LLM provider + 真 harness/captureRun 路径）。
//
// 每个用例断言一条【可观测行为】，不依赖真实上游、不依赖数据库（TestMain 的
// DSN 缺失分支会让非 DB 测试照常运行）。R87 结论全部来自本文件的实际输出。

import (
	"context"
	"encoding/json"
	"iter"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

// r87FakeProvider is a scripted llm.Provider: fn receives the 1-based call index.
type r87FakeProvider struct {
	calls int32
	fn    func(call int, ctx context.Context, yield func(llm.StreamEvent, error) bool)
}

func (p *r87FakeProvider) Stream(ctx context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		call := int(atomic.AddInt32(&p.calls, 1))
		p.fn(call, ctx, yield)
	}
}

func (p *r87FakeProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	acc := llm.NewAccumulator()
	for ev, err := range p.Stream(ctx, req) {
		if err != nil {
			return llm.Message{}, "", llm.Usage{}, err
		}
		acc.Add(ev)
	}
	return acc.Message(), acc.StopReason, acc.Usage, nil
}

func r87Text(turn, stop string) func(yield func(llm.StreamEvent, error) bool) {
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{Type: llm.SETextDelta, Text: turn}, nil)
		yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: stop}, nil)
		yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
	}
}

func r87ToolCall(id, name, input string) func(yield func(llm.StreamEvent, error) bool) {
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{Type: llm.SEToolUseStart, ToolID: id, ToolName: name}, nil)
		yield(llm.StreamEvent{Type: llm.SEToolInputJSON, Text: input}, nil)
		yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "tool_use"}, nil)
		yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
	}
}

// r87ProbeTool builds a tool whose handler records every input it was actually
// given, so the harness's own gates (jsonValid coercion, schema validation) can
// be observed rather than assumed.
type r87ProbeTool struct {
	name    string
	raw     bool
	got     []string
	runs    int32
	run     func(ctx context.Context, in string) (actool.Result, error)
	schema  map[string]any
	concur  bool
	panicky bool
}

func (p *r87ProbeTool) Name() string        { return p.name }
func (p *r87ProbeTool) Description() string { return "probe" }
func (p *r87ProbeTool) Prompt() string      { return "" }
func (p *r87ProbeTool) InputSchema() map[string]any {
	if p.schema != nil {
		return p.schema
	}
	return map[string]any{"type": "object", "properties": map[string]any{"content": map[string]any{"type": "string"}}}
}
func (p *r87ProbeTool) IsReadOnly(json.RawMessage) bool        { return true }
func (p *r87ProbeTool) IsConcurrencySafe(json.RawMessage) bool { return p.concur }
func (p *r87ProbeTool) CheckPermissions(context.Context, json.RawMessage, permission.Context) permission.Decision {
	return permission.Allowed()
}
func (p *r87ProbeTool) AcceptsRawInput() bool { return p.raw }
func (p *r87ProbeTool) Call(ctx context.Context, in json.RawMessage, _ *actool.ToolContext) (actool.Result, error) {
	atomic.AddInt32(&p.runs, 1)
	p.got = append(p.got, string(in))
	if p.panicky {
		panic("probe tool exploded")
	}
	if p.run != nil {
		return p.run(ctx, string(in))
	}
	return actool.Text("ok"), nil
}

func r87Opts(p llm.Provider, tools []actool.CoreTool) agentcore.Options {
	return agentcore.Options{
		Provider:       p,
		Tools:          tools,
		PermissionMode: permission.ModeBypass,
		WorkingDir:     "",
		MaxTurns:       6,
		Settlement:     &harness.Settlement{Prompt: "R87-WRAPUP", MaxTurns: 2},
	}
}

// Fault 1 — provider errors before any output: the run must terminate (no retry
// storm), report model_error, and persist exactly one result activity.
func TestR87FaultProviderError(t *testing.T) {
	boom := errR87("gateway 500")
	p := &r87FakeProvider{fn: func(_ int, _ context.Context, yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{}, boom)
	}}
	var acts []db.Activity
	_, reason, err := captureRun(context.Background(), r87Opts(p, nil), "go", func(a db.Activity) { acts = append(acts, a) })
	if err == nil || !strings.Contains(err.Error(), "gateway 500") {
		t.Fatalf("provider error not surfaced: %v", err)
	}
	if reason != harness.ReasonModelError {
		t.Fatalf("reason=%q want %q", reason, harness.ReasonModelError)
	}
	if n := int(p.calls); n != 1 {
		t.Fatalf("provider called %d times for a hard error; want 1 (no in-loop retry)", n)
	}
	res := 0
	for _, a := range acts {
		if a.Kind == "result" {
			res++
		}
	}
	if res != 1 {
		t.Fatalf("result activities=%d want exactly 1; acts=%+v", res, acts)
	}
}

// Fault 2 — malformed (truncated) tool arguments. noa's Compress opts out of
// schema validation precisely so ParseCompressArgs can repair a truncated call,
// so the bytes the tool handler receives are the observable contract. This test
// pins what the harness actually delivers.
func TestR87FaultTruncatedToolInputReachesHandlerVerbatim(t *testing.T) {
	const truncated = `{"content":[{"startId":"m00001","endId":"m00009","summary":"x"},{"startId":"m00`
	probe := &r87ProbeTool{name: "Probe", raw: true}
	p := &r87FakeProvider{fn: func(call int, _ context.Context, yield func(llm.StreamEvent, error) bool) {
		if call == 1 {
			r87ToolCall("c1", "Probe", truncated)(yield)
			return
		}
		r87Text("done", "end_turn")(yield)
	}}
	_, _, _ = captureRun(context.Background(), r87Opts(p, []actool.CoreTool{probe}), "go", nil)
	if len(probe.got) != 1 {
		t.Fatalf("probe ran %d times; want 1", len(probe.got))
	}
	// F254/R312 re-derived this finding. The harness USED to replace truncated JSON
	// with "{}" before dispatch, so the repair path the tool exists for never saw the
	// bytes — this test pinned that (shipped-bad) coercion. It now hands AcceptsRawInput
	// tools the raw bytes verbatim (which is what this test's name always claimed), and
	// only NON-raw tools get the "error, never run" treatment. Compress is raw, so it
	// must receive exactly what arrived.
	if probe.got[0] != truncated {
		t.Fatalf("handler received %q; want the verbatim truncated bytes %q (R87: AcceptsRawInput tools must see raw input)", probe.got[0], truncated)
	}
}

// Fault 3 — a model call that never returns. MaxDuration is documented as the
// run's wall-clock budget; this pins whether it can actually end a hung MODEL
// call (tools are bounded separately, and that path is covered below).
func TestR87FaultHungModelCallIsNotBoundedByMaxDuration(t *testing.T) {
	subCtx := make(chan context.Context, 1)
	p := &r87FakeProvider{fn: func(_ int, ctx context.Context, _ func(llm.StreamEvent, error) bool) {
		subCtx <- ctx
		select {
		case <-ctx.Done():
		case <-time.After(1500 * time.Millisecond): // safety: never hang the suite
		}
	}}
	opts := r87Opts(p, nil)
	opts.MaxDuration = 150 * time.Millisecond
	done := make(chan struct{})
	go func() { _, _, _ = captureRun(context.Background(), opts, "go", nil); close(done) }()
	got := <-subCtx
	select {
	case <-got.Done():
		t.Fatalf("model ctx was cancelled (err=%v) — MaxDuration now bounds model calls; update R87 finding", got.Err())
	case <-time.After(600 * time.Millisecond):
		// expected: the deadline lives on toolCtx only, so the model call outlives it.
	}
	<-done
}

// Fault 4 — a tool that outlives the wall-clock budget: this is the path that is
// bounded. It must settle (wrap-up prompt injected) and finish as `timeout`, not
// as a generic model error.
func TestR87FaultHungToolIsInterruptedAndSettles(t *testing.T) {
	slow := &r87ProbeTool{name: "Probe", run: func(ctx context.Context, _ string) (actool.Result, error) {
		<-ctx.Done()
		return actool.Errorf("interrupted"), nil
	}}
	p := &r87FakeProvider{fn: func(call int, _ context.Context, yield func(llm.StreamEvent, error) bool) {
		if call == 1 {
			r87ToolCall("c1", "Probe", `{}`)(yield)
			return
		}
		r87Text("settled", "end_turn")(yield)
	}}
	opts := r87Opts(p, []actool.CoreTool{slow})
	opts.MaxDuration = 150 * time.Millisecond
	_, reason, _ := captureRun(context.Background(), opts, "go", nil)
	if reason != harness.ReasonTimeout {
		t.Fatalf("reason=%q want %q (wrap-up path)", reason, harness.ReasonTimeout)
	}
	if opts.Settlement.Prompt == "" {
		t.Fatal("settlement prompt missing from fixture")
	}
	if int(p.calls) < 2 {
		t.Fatalf("provider calls=%d; a settled run must take another turn after wrap-up", p.calls)
	}
}

// Fault 5 — a tool returning a very large result must be capped at the single
// post-tool choke point, with the overflow persisted rather than silently lost.
func TestR87FaultHugeToolOutputIsCapped(t *testing.T) {
	big := strings.Repeat("A", 200000)
	probe := &r87ProbeTool{name: "Probe", run: func(context.Context, string) (actool.Result, error) {
		return actool.Text(big), nil
	}}
	var resultText string
	p := &r87FakeProvider{fn: func(call int, _ context.Context, yield func(llm.StreamEvent, error) bool) {
		if call == 1 {
			r87ToolCall("c1", "Probe", `{}`)(yield)
			return
		}
		r87Text("done", "end_turn")(yield)
	}}
	opts := r87Opts(p, []actool.CoreTool{probe})
	opts.ToolOutputDir = t.TempDir()
	opts.MaxToolOutputChars = 2000
	_, _, _ = captureRun(context.Background(), opts, "go", func(a db.Activity) {
		if a.Kind == "tool_result" {
			resultText = a.Detail
		}
	})
	if resultText == "" {
		t.Fatal("no tool_result activity captured")
	}
	if len(resultText) > 4000 {
		t.Fatalf("tool_result reached the model with %d bytes; the 2000-char cap did not apply", len(resultText))
	}
	if !strings.Contains(resultText, "persisted-output") {
		t.Fatalf("overflow was discarded rather than persisted: %q", resultText[len(resultText)-200:])
	}
}

// Fault 6 — a panicking tool handler. guardPanic is the agent layer's last line
// of defence, so the run must continue with an error result instead of the
// process dying (the harness runs handlers on its own goroutines).
func TestR87FaultPanickingToolBecomesAnError(t *testing.T) {
	probe := &r87ProbeTool{name: "Probe", panicky: true}
	var sawErr bool
	var text string
	p := &r87FakeProvider{fn: func(call int, _ context.Context, yield func(llm.StreamEvent, error) bool) {
		if call == 1 {
			r87ToolCall("c1", "Probe", `{}`)(yield)
			return
		}
		r87Text("done", "end_turn")(yield)
	}}
	opts := r87Opts(p, []actool.CoreTool{guardPanic(probe)})
	_, reason, err := captureRun(context.Background(), opts, "go", func(a db.Activity) {
		if a.Kind == "tool_result" {
			sawErr, text = a.IsError, a.Detail
		}
	})
	if err != nil {
		t.Fatalf("panic escaped the guard: %v", err)
	}
	if reason != harness.ReasonCompleted {
		t.Fatalf("reason=%q; a guarded panic must not end the run abnormally", reason)
	}
	if !sawErr || !strings.Contains(text, "内部错误") {
		t.Fatalf("panic was not turned into a visible tool error: isError=%v text=%q", sawErr, text)
	}
}

// Fault 7 — the model calls the SAME tool forever. There must be a bound, and the
// run must finish with max_turns rather than looping forever.
func TestR87FaultRepeatedToolCallIsBoundedByMaxTurns(t *testing.T) {
	probe := &r87ProbeTool{name: "Probe"}
	p := &r87FakeProvider{fn: func(_ int, _ context.Context, yield func(llm.StreamEvent, error) bool) {
		r87ToolCall("c1", "Probe", `{}`)(yield) // same call, every turn
	}}
	opts := r87Opts(p, []actool.CoreTool{probe})
	opts.MaxTurns = 3
	opts.Settlement = nil // isolate the turn budget from the wrap-up phase
	_, reason, _ := captureRun(context.Background(), opts, "go", nil)
	if reason != harness.ReasonMaxTurns {
		t.Fatalf("reason=%q want %q", reason, harness.ReasonMaxTurns)
	}
	if n := int(atomic.LoadInt32(&probe.runs)); n != 3 {
		t.Fatalf("tool ran %d times; want exactly MaxTurns=3", n)
	}
}

// Invariant — every tool_use must be answered by exactly one tool_result in the
// transcript the model sees, including the interrupted case. An unpaired block is
// what strict providers reject outright.
func TestR87InvariantToolBlocksArePairedOnInterrupt(t *testing.T) {
	slow := &r87ProbeTool{name: "Probe", run: func(ctx context.Context, _ string) (actool.Result, error) {
		<-ctx.Done()
		return actool.Errorf("interrupted"), nil
	}}
	p := &r87FakeProvider{fn: func(call int, _ context.Context, yield func(llm.StreamEvent, error) bool) {
		r87ToolCall("c1", "Probe", `{}`)(yield)
	}}
	opts := r87Opts(p, []actool.CoreTool{slow})
	opts.MaxDuration = 120 * time.Millisecond
	opts.Settlement = nil
	sess := agentcore.NewSession(opts)
	t.Cleanup(func() { _ = sess.Close() })
	_, _, _ = captureRunSession(context.Background(), sess, "go", nil)
	msgs := sess.Messages()
	uses, results := 0, 0
	for _, m := range msgs {
		for _, b := range m.Content {
			switch b.Type {
			case llm.BlockToolUse:
				uses++
			case llm.BlockToolResult:
				results++
			}
		}
	}
	if uses == 0 || uses != results {
		t.Fatalf("tool_use=%d tool_result=%d in the recorded history; blocks must pair 1:1", uses, results)
	}
}

// --- helpers ---

type errR87 string

func (e errR87) Error() string { return string(e) }
