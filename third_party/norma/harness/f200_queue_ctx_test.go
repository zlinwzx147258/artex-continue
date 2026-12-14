package harness

import (
	"context"
	"encoding/json"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

// F200 · the queued-tool hole R165 found in F194's interrupt grace.
//
// F194 gave a tool that was ALREADY RUNNING a bounded grace to return its own
// result after toolCtx was cancelled. R165 measured that the SAME false negative
// survived on a different path: run()'s tail calls processQueue(), and
// canStartLocked only ever looked at tool STATUS, never at ctx. So a tool still
// sitting in stQueued could be STARTED after the run's deadline had already
// fired, on an argument context that was already dead ("CONFIRMED: a tool is
// STARTED after the deadline, on an already-cancelled ctx (ctx.Err() = context
// canceled)"). A tool that does not observe ctx — insert_assets' handler is
// `func(_ context.Context, ...)` — commits anyway: the write lands, and the model
// is told "tool execution interrupted". R193's false negative, relocated.
//
// The grace cannot cover this by construction: it only buys time for work that is
// already in flight, and anything started inside the window is a NEW commit
// racing what is left of a 100ms budget (R165 measured a 200ms commit crossing it:
// c2 = interrupted, yet second-commit had happened).
//
// The fix gates processQueue on the executor's snapshot of toolCtx: once it is
// done, nothing new starts, safe or not. Queued tools are left in stQueued on
// purpose — drain() leaves them alone, stillExecuting() ignores them (so the
// grace is not spent waiting for work that will never happen), and results()
// reports them interrupted, exactly as before.

// f200Tool is a tool whose start is observable. It records the ctx.Err() it was
// handed at ENTRY (the evidence R165 quoted), signal on started if non-nil, and
// takes delay to finish a side effect that deliberately ignores ctx — the shape of
// insert_assets' commit.
type f200Tool struct {
	name     string
	safe     bool
	delay    time.Duration
	result   string
	onStart  func(ctxErr error)
	sideDone *atomic.Bool
	waitCtx  bool // block until ctx is done before returning (in-flight shape)
}

func (t *f200Tool) Name() string        { return t.name }
func (t *f200Tool) Description() string { return t.name }
func (t *f200Tool) Prompt() string      { return "" }
func (t *f200Tool) InputSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (t *f200Tool) IsReadOnly(json.RawMessage) bool        { return false }
func (t *f200Tool) IsConcurrencySafe(json.RawMessage) bool { return t.safe }
func (t *f200Tool) CheckPermissions(context.Context, json.RawMessage, permission.Context) permission.Decision {
	return permission.Allowed()
}

func (t *f200Tool) Call(ctx context.Context, _ json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
	if t.onStart != nil {
		t.onStart(ctx.Err())
	}
	if t.waitCtx {
		<-ctx.Done()
	}
	if t.delay > 0 {
		time.Sleep(t.delay) // the commit: does NOT observe ctx
	}
	if t.sideDone != nil {
		t.sideDone.Store(true)
	}
	return tool.Text(t.result), nil
}

// f200Run drives one tool turn under a wall-clock budget and returns the terminal
// state plus elapsed time. A guard keeps a regression from hanging the suite.
func f200Run(t *testing.T, in QueryInput, turns [][]llm.StreamEvent) (*Terminal, time.Duration) {
	t.Helper()
	m := &scriptedModel{turns: turns}
	start := time.Now()
	done := make(chan *Terminal, 1)
	go func() { done <- drain(t, in, QueryDeps{CallModel: m.call}) }()
	select {
	case term := <-done:
		return term, time.Since(start)
	case <-time.After(10 * time.Second):
		t.Fatal("run never returned: the interrupt path lost its wall-clock bound")
		return nil, 0
	}
}

// f200Result finds the tool_result the MODEL was handed for id.
func f200Result(t *testing.T, term *Terminal, id string) (text string, isError, found bool) {
	t.Helper()
	for _, msg := range term.Messages {
		for _, c := range msg.Content {
			if c.Type != llm.BlockToolResult || c.ToolUseID != id {
				continue
			}
			var b strings.Builder
			for _, cc := range c.Content {
				b.WriteString(cc.Text)
			}
			return b.String(), c.IsError, true
		}
	}
	return "", false, false
}

// TestF200QueuedToolNeverStartsOnDeadCtx is the RED (before the fix) / GREEN
// (after) case for R165's finding.
//
// Shape: "blocker" holds the executor exclusively (non-safe, so it is exclusive and
// blocks everything queued behind it) until the deadline cancels it; "second_commit"
// is queued behind it. When blocker returns inside the interrupt grace, the old
// run() tail called processQueue() and STARTED second_commit — on an already
// cancelled ctx — whose commit then landed after the run had already told the model
// "interrupted".
func TestF200QueuedToolNeverStartsOnDeadCtx(t *testing.T) {
	var queuedStarted, queuedCtxErr, queuedCommitted atomic.Bool
	var queuedCtxErrText atomic.Value

	blocker := &f200Tool{name: "blocker", safe: false, waitCtx: true, result: "blocker done"}
	queued := &f200Tool{
		name: "second_commit", safe: false,
		// Longer than the whole grace: started inside the window, the commit crosses it.
		delay: 200 * time.Millisecond, result: "second-commit landed",
		sideDone: &queuedCommitted,
		onStart: func(err error) {
			queuedStarted.Store(true)
			if err != nil {
				queuedCtxErr.Store(true)
				queuedCtxErrText.Store(err.Error())
			}
		},
	}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(blocker, queued),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		MaxDuration:    100 * time.Millisecond,
	}
	term, _ := f200Run(t, in, [][]llm.StreamEvent{
		{
			{Type: llm.SEToolUseStart, ToolID: "c1", ToolName: "blocker"},
			{Type: llm.SEToolInputJSON, Text: `{}`},
			{Type: llm.SEToolUseStart, ToolID: "c2", ToolName: "second_commit"},
			{Type: llm.SEToolInputJSON, Text: `{}`},
			{Type: llm.SEMessageDelta, StopReason: "tool_use"},
			{Type: llm.SEMessageStop},
		},
		textTurn("done"),
	})

	if queuedStarted.Load() {
		t.Fatalf("R165 gap: the queued tool was STARTED after the deadline, on an already-cancelled ctx (ctx.Err()=%v). "+
			"Its ctx-ignoring commit lands, but the model is told interrupted — F194's false negative moved to queued tools",
			queuedCtxErrText.Load())
	}
	if queuedCtxErr.Load() {
		t.Fatalf("queued tool received a dead ctx (ctx.Err()=%v) and should never have been started", queuedCtxErrText.Load())
	}

	// Query must have returned BEFORE the queued tool could commit (it never ran).
	if queuedCommitted.Load() {
		t.Fatal("the queued tool's side effect landed even though it was never allowed to start")
	}

	// The refused tool is still reported honestly, not silently dropped.
	text, isErr, found := f200Result(t, term, "c2")
	if !found {
		t.Fatal("the refused queued tool has NO result in the transcript: a silent drop")
	}
	if !isErr || !strings.Contains(text, "tool execution interrupted") {
		t.Fatalf("refused queued tool must be reported interrupted (is_error=true); got %q isErr=%v", text, isErr)
	}
	// And the run still reports why it stopped.
	if term.Reason != ReasonTimeout {
		t.Fatalf("reason=%v, want %v", term.Reason, ReasonTimeout)
	}
}

// TestF200LiveRunStillStartsQueuedTools is the concurrency GREEN: with a live ctx
// the gate must be a no-op. A non-safe tool queued behind another non-safe tool
// must still start when the slot frees, run to its own result, and both results
// must reach the model in arrival order.
func TestF200LiveRunStillStartsQueuedTools(t *testing.T) {
	var firstDone, secondDone atomic.Bool
	var secondCtxErr atomic.Bool

	first := &f200Tool{name: "first", safe: false, delay: 20 * time.Millisecond, result: "FIRST-OK", sideDone: &firstDone}
	second := &f200Tool{
		name: "second", safe: false, delay: 20 * time.Millisecond, result: "SECOND-OK", sideDone: &secondDone,
		onStart: func(err error) { secondCtxErr.Store(err != nil) },
	}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(first, second),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
	}
	term, _ := f200Run(t, in, [][]llm.StreamEvent{
		{
			{Type: llm.SEToolUseStart, ToolID: "c1", ToolName: "first"},
			{Type: llm.SEToolInputJSON, Text: `{}`},
			{Type: llm.SEToolUseStart, ToolID: "c2", ToolName: "second"},
			{Type: llm.SEToolInputJSON, Text: `{}`},
			{Type: llm.SEMessageDelta, StopReason: "tool_use"},
			{Type: llm.SEMessageStop},
		},
		textTurn("done"),
	})

	if !firstDone.Load() || !secondDone.Load() {
		t.Fatalf("queued tool did not run on a LIVE ctx (first=%v second=%v): the F200 gate broke normal concurrency",
			firstDone.Load(), secondDone.Load())
	}
	if secondCtxErr.Load() {
		t.Fatal("a tool on a live run was handed a dead ctx")
	}
	if term.Reason != ReasonCompleted {
		t.Fatalf("reason=%v, want %v (a healthy run must still complete)", term.Reason, ReasonCompleted)
	}
	for id, want := range map[string]string{"c1": "FIRST-OK", "c2": "SECOND-OK"} {
		text, isErr, found := f200Result(t, term, id)
		if !found {
			t.Fatalf("no result for %s", id)
		}
		if isErr || !strings.Contains(text, want) {
			t.Fatalf("%s: model got %q isErr=%v; want %q", id, text, isErr, want)
		}
	}
}

// TestF200QueuedToolReportsInterruptedNotEmpty guards the failure mode the gate
// could have introduced: a tool left in stQueued must still produce a result
// block for the MODEL, so the transcript stays one-result-per-tool_use and the
// resumed conversation is well formed.
func TestF200QueuedToolReportsInterruptedNotEmpty(t *testing.T) {
	blocker := &f200Tool{name: "blocker", safe: false, waitCtx: true, result: "blocker done"}
	never := &f200Tool{name: "never", safe: false, result: "never ran"}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(blocker, never),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		MaxDuration:    100 * time.Millisecond,
	}
	term, _ := f200Run(t, in, [][]llm.StreamEvent{
		{
			{Type: llm.SEToolUseStart, ToolID: "c1", ToolName: "blocker"},
			{Type: llm.SEToolInputJSON, Text: `{}`},
			{Type: llm.SEToolUseStart, ToolID: "c2", ToolName: "never"},
			{Type: llm.SEToolInputJSON, Text: `{}`},
			{Type: llm.SEMessageDelta, StopReason: "tool_use"},
			{Type: llm.SEMessageStop},
		},
		textTurn("done"),
	})

	// Exactly one result per tool_use, both non-empty and error-flagged.
	count := 0
	for _, msg := range term.Messages {
		for _, c := range msg.Content {
			if c.Type != llm.BlockToolResult {
				continue
			}
			count++
			if len(c.Content) == 0 {
				t.Fatalf("tool_result for %s is EMPTY: the queued tool was silently dropped", c.ToolUseID)
			}
			if c.ToolUseID == "c2" && (!c.IsError || !strings.Contains(c.Content[0].Text, "tool execution interrupted")) {
				t.Fatalf("refused tool must report interrupted; got %q isErr=%v", c.Content[0].Text, c.IsError)
			}
		}
	}
	if count != 2 {
		t.Fatalf("tool_result blocks=%d, want 2 (one per tool_use)", count)
	}
}
