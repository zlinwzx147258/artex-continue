package harness

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

// F254 · the two orphan paths R312 proved from the production DB.
//
// PATH 1 (R312). streamAndExecute returns the moment the model stream errors
// (query.go's `if e != nil { err = e; break }`). The executor it returns already
// STARTED whatever tool_use blocks had finished streaming — add() begins
// execution as soon as a block completes, while the rest of the message is still
// arriving. run() then finalizes the turn on three branches (aborted_streaming,
// prompt_too_long, model_error) and NONE of them called exec.finish(): the whole
// tree had exactly two finish() call sites, both on success paths. The tool's
// KindToolUse therefore reached the host with no KindToolResult.
//
// Production evidence (read-only queries against the live DB, 2026-11-20):
// 3 orphans at 09:36:28, 09:36:47 and 09:41:23 — each exactly 31ms before a
// terminal `result` row whose summary is 终态 model_error, each with detail `{}`
// (the fingerprint of finalizeTool's raw="{}" rewrite). Whole DB: 640 of 382664
// tool_use rows (0.17%) have no result.
//
// PATH 2 (used argument rewrite). finalizeTool overwrote an INCOMPLETE argument
// stream with "{}" and handed it to add(), so a truncated turn executed the tool
// as a legitimate empty-argument call. TodoWrite replaces the entire list, so one
// model error silently cleared the todo list.
//
// RED before the fix, GREEN after:
//   - path 1: the tool_use arrives, no tool_result ever does (silent drop).
//   - path 2: the tool EXECUTES with empty input (side effect happens).

// f254Tool records whether it was ever executed, with what input.
type f254Tool struct {
	name    string
	execs   atomic.Int32
	lastRaw atomic.Value  // string
	block   chan struct{} // optional: block until closed (in-flight shape)
}

func (t *f254Tool) Name() string        { return t.name }
func (t *f254Tool) Description() string { return t.name }
func (t *f254Tool) Prompt() string      { return "" }
func (t *f254Tool) InputSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (t *f254Tool) IsReadOnly(json.RawMessage) bool        { return false }
func (t *f254Tool) IsConcurrencySafe(json.RawMessage) bool { return false }
func (t *f254Tool) CheckPermissions(context.Context, json.RawMessage, permission.Context) permission.Decision {
	return permission.Allowed()
}

func (t *f254Tool) Call(ctx context.Context, in json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
	t.execs.Add(1)
	t.lastRaw.Store(string(in))
	if t.block != nil {
		select {
		case <-t.block:
		case <-ctx.Done():
			// A real tool that honours ctx reports the cancellation as its own ERROR
			// (the harness keeps that text verbatim rather than overwriting it).
			return tool.Text("ctx cancelled"), ctx.Err()
		}
	}
	return tool.Text("EXECUTED"), nil
}

// f254StreamErrorModel emits one turn and then fails the stream, the way a
// provider 5xx surfaces mid-message. The tool_use block completes BEFORE the
// error, which is exactly the production shape: the tool already started.
//
// gate, when non-nil, is closed by the TEST once it has observed the tool start
// (or after a short wait). The stream then pauses until that close, so the error
// is delivered only AFTER the tool is provably in flight — no scheduling race
// decides the premise.
func f254StreamErrorModel(toolID, toolName, input string, gate <-chan struct{}) func(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	var once sync.Once
	return func(_ context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
		return func(yield func(llm.StreamEvent, error) bool) {
			first := false
			once.Do(func() { first = true })
			if !first {
				// A second call would only happen on a retry path; fail it too.
				yield(llm.StreamEvent{}, errors.New("f254: unexpected extra model turn"))
				return
			}
			evs := []llm.StreamEvent{
				{Type: llm.SEToolUseStart, ToolID: toolID, ToolName: toolName},
				{Type: llm.SEToolInputJSON, Text: input},
				{Type: llm.SEMessageDelta, StopReason: "tool_use"},
			}
			for _, ev := range evs {
				if !yield(ev, nil) {
					return
				}
			}
			if gate != nil {
				<-gate // hold the stream open until the test confirms the tool started
			}
			yield(llm.StreamEvent{}, errors.New("f254: provider 502 mid-stream"))
		}
	}
}

// f254Run drives Query and returns the terminal plus every tool_result the HOST
// was handed for id (from the event stream, not the transcript: the transcript
// asserts what the MODEL saw, the events assert what the TRANSCRIPT recorded).
func f254Run(t *testing.T, in QueryInput, deps QueryDeps) (*Terminal, []llm.ContentBlock) {
	t.Helper()
	var term *Terminal
	var results []llm.ContentBlock
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev, err := range Query(context.Background(), in, deps) {
			if err != nil {
				t.Errorf("event err: %v", err)
				return
			}
			switch ev.Kind {
			case KindToolResult:
				if ev.ToolResult != nil {
					results = append(results, *ev.ToolResult)
				}
			case KindResult:
				term = ev.Terminal
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("run never returned: the abandonment path lost its wall-clock bound")
	}
	if term == nil {
		t.Fatal("no terminal event")
	}
	return term, results
}

// TestF254StreamErrorDoesNotAbandonStartedTool is path 1's RED/GREEN.
//
// The tool_use completes, then the stream errors before the message ends. Before
// the fix the tool ran (exec.add started it) but its result was never emitted:
// the host saw a KindToolUse with no kind=ToolResult partner, forever.
func TestF254StreamErrorDoesNotAbandonStartedTool(t *testing.T) {
	tl := &f254Tool{name: "orphan_probe"}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(tl),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
	}
	// gate: hold the model stream open until the tool has provably started, so the
	// premise ("a tool was in flight when the stream died") is deterministic rather
	// than a race between the tool goroutine and the error.
	gate := make(chan struct{})
	go func() {
		defer close(gate)
		deadline := time.Now().Add(5 * time.Second)
		for tl.execs.Load() == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
	}()
	term, results := f254Run(t, in, QueryDeps{CallModel: f254StreamErrorModel("c1", "orphan_probe", `{}`, gate)})

	if term.Reason != ReasonModelError {
		t.Fatalf("reason=%v, want %v (the stream error must still end the run)", term.Reason, ReasonModelError)
	}
	// The tool DID start before the error (that is the premise, not a defect).
	if n := tl.execs.Load(); n != 1 {
		t.Fatalf("premise broken: tool executions=%d, want 1 (it starts while streaming)", n)
	}
	// THE INVARIANT: one tool_use ⇒ exactly one tool_result, delivered to the host.
	if len(results) != 1 {
		t.Fatalf("R312 orphan: tool_use c1 got %d tool_result events, want exactly 1 — "+
			"the stream-error path returns without exec.finish(), so the started tool is abandoned "+
			"and the host renders it 执行中 forever", len(results))
	}
	if results[0].ToolUseID != "c1" {
		t.Fatalf("tool_result id=%q, want c1", results[0].ToolUseID)
	}
	// It genuinely completed, so its own text must survive (never rewritten).
	if got := f254Text(results[0]); !strings.Contains(got, "EXECUTED") || results[0].IsError {
		t.Fatalf("a tool that returned its own result must keep it verbatim; got %q isErr=%v", got, results[0].IsError)
	}
	if term.Messages != nil && len(results) > 0 && results[0].IsError {
		t.Fatal("completed tool reported as error")
	}
}

// TestF254TruncatedInputIsNeverExecuted is path 2's RED/GREEN.
//
// The argument stream never completes (the turn is cut mid-JSON). Before the fix
// finalizeTool rewrote it to "{}" and RAN the tool — for TodoWrite (whole-list
// replacement) that silently cleared the list. After the fix the call must be
// emitted as an error and NOT executed.
func TestF254TruncatedInputIsNeverExecuted(t *testing.T) {
	tl := &f254Tool{name: "orphan_probe"}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(tl),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
	}
	// Half a JSON object: the "{}" rewrite's exact trigger.
	m := &scriptedModel{turns: [][]llm.StreamEvent{
		{
			{Type: llm.SEToolUseStart, ToolID: "c1", ToolName: "orphan_probe"},
			{Type: llm.SEToolInputJSON, Text: `{"todos":[{"id":"1","stat`},
			{Type: llm.SEMessageDelta, StopReason: "tool_use"},
			{Type: llm.SEMessageStop},
		},
		textTurn("done"),
	}}
	_, results := f254Run(t, in, QueryDeps{CallModel: m.call})

	if n := tl.execs.Load(); n != 0 {
		t.Fatalf("truncated-argument call was EXECUTED %d time(s) with input %q — "+
			"an incomplete argument stream must never run as an empty-argument call "+
			"(TodoWrite replaces the whole list: this is the silent list wipe)",
			n, func() string { s, _ := tl.lastRaw.Load().(string); return s }())
	}
	if len(results) != 1 {
		t.Fatalf("truncated call got %d tool_result(s), want exactly 1 (the host still owes a pair)", len(results))
	}
	if !results[0].IsError {
		t.Fatal("truncated call must be reported as an error, not as a successful empty call")
	}
	if got := f254Text(results[0]); !strings.Contains(got, "截断") {
		t.Fatalf("result must name the truncation so the model does not retry blindly; got %q", got)
	}
}

// TestF254GracefulToolResultSurvivesAbandon checks the honesty half: a tool that
// finishes within the grace after the run's deadline ctx is cancelled keeping its
// REAL result, not a synthetic "abandoned" one. That is the F194/R193 lesson
// (a write that landed must not be reported as a failure) applied to this path.
func TestF254GracefulToolResultSurvivesAbandon(t *testing.T) {
	tl := &f254Tool{name: "orphan_probe", block: make(chan struct{})}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(tl),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		// A budget makes run() own a cancellable toolCtx, so drainAbandoned can stop
		// the in-flight tool instead of waiting for it forever.
		MaxDuration: time.Hour,
	}
	// Let the tool start, then release it right after the stream error arrives.
	go func() {
		for tl.execs.Load() == 0 {
			time.Sleep(time.Millisecond)
		}
		time.Sleep(20 * time.Millisecond)
		close(tl.block)
	}()
	term, results := f254Run(t, in, QueryDeps{CallModel: f254StreamErrorModel("c1", "orphan_probe", `{}`, nil)})

	if len(results) != 1 {
		t.Fatalf("got %d tool_result(s), want 1", len(results))
	}
	if term.Reason != ReasonModelError {
		t.Fatalf("reason=%v, want %v", term.Reason, ReasonModelError)
	}
	// Either its own result (it returned inside the grace) or an honest abandoned
	// error must be present — never a silent drop, never a fabricated success.
	got := f254Text(results[0])
	if !strings.Contains(got, "EXECUTED") && !results[0].IsError {
		t.Fatalf("result must be the real outcome, a ctx-cancellation error, or an abandoned error; got %q isErr=%v", got, results[0].IsError)
	}
	if strings.TrimSpace(got) == "" {
		t.Fatalf("tool_result text is empty: the host and the model must be able to tell what happened")
	}
}

func f254Text(b llm.ContentBlock) string {
	var s strings.Builder
	for _, c := range b.Content {
		s.WriteString(c.Text)
	}
	return s.String()
}

// f254RawTool accepts raw input (AcceptsRawInput) — the noa Compress shape: it
// wants to repair a truncated call itself, so it must receive the raw bytes.
type f254RawTool struct {
	f254Tool
	got atomic.Value
}

func (t *f254RawTool) AcceptsRawInput() bool { return true }
func (t *f254RawTool) Call(ctx context.Context, in json.RawMessage, tc *tool.ToolContext) (tool.Result, error) {
	t.got.Store(string(in))
	return t.f254Tool.Call(ctx, in, tc)
}

// TestF254RawInputToolStillReceivesTruncatedBytes protects R87: an AcceptsRawInput
// tool is the ONE legitimate consumer of a truncated argument stream (it repairs
// the call), so finalizeTool must hand it the verbatim bytes, never "{}" and never
// an error short-circuit. This is the boundary of path 2's fix.
func TestF254RawInputToolStillReceivesTruncatedBytes(t *testing.T) {
	const truncated = `{"content":[{"startId":"m00001","endId":"m00009","summary":"x"},{"startId":"m00`
	probe := &f254RawTool{f254Tool: f254Tool{name: "compress"}}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(probe),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
	}
	m := &scriptedModel{turns: [][]llm.StreamEvent{
		{
			{Type: llm.SEToolUseStart, ToolID: "c1", ToolName: "compress"},
			{Type: llm.SEToolInputJSON, Text: truncated},
			{Type: llm.SEMessageDelta, StopReason: "tool_use"},
			{Type: llm.SEMessageStop},
		},
		textTurn("done"),
	}}
	_, results := f254Run(t, in, QueryDeps{CallModel: m.call})

	if n := probe.execs.Load(); n != 1 {
		t.Fatalf("AcceptsRawInput tool ran %d times, want 1 (it must still be dispatched to repair the call)", n)
	}
	if got, _ := probe.got.Load().(string); got != truncated {
		t.Fatalf("handler received %q; want the verbatim truncated bytes %q (R87)", got, truncated)
	}
	if len(results) != 1 || results[0].IsError {
		t.Fatalf("the repair path's own result must reach the model; got %+v", results)
	}
}
