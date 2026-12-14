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

// F194 · the "asset write-back false negative" (R193).
//
// R193 measured it in production: toolCtx is cancelled at the run's wall-clock
// deadline (22043 at 22:53:03.705, 22456 at 00:45:06.809, 22522 at
// 01:05:28.341) while insert_assets' DB transaction was still committing — the
// asset rows landed 1ms/9ms/30ms LATER (14294 at .706; 14325-14327 at .818;
// 14328-14329 at .371). The tool's work therefore DID happen, but the harness
// synthesized "tool execution interrupted" the instant the ctx fired, so the
// model never learned the written asset ids and writes.Assets stayed 0.
//
// The fix gives in-flight tools a short, bounded grace to return their OWN
// result before anything is synthesized. The tests below pin both directions:
// a tool that completes just after the interrupt is reported honestly (RED
// before the fix), and a tool that really hangs is still reported interrupted
// within the bound (GREEN — the fix must not mask a real interrupt, and must
// not make a timeout slow).

// f194Tool blocks on the tool context, then takes `after` to finish its side
// effect (a commit that does not observe ctx) and returns result.
func f194Tool(name string, after time.Duration, result string, isErr bool) tool.CoreTool {
	return tool.Build(tool.Spec{
		Name:       name,
		Schema:     map[string]any{"type": "object", "properties": map[string]any{}},
		ReadOnly:   func(json.RawMessage) bool { return false },
		Concurrent: func(json.RawMessage) bool { return false },
		Run: func(ctx context.Context, _ json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			<-ctx.Done()
			if after > 0 {
				time.Sleep(after)
			}
			if isErr {
				return tool.Errorf(result), nil
			}
			return tool.Text(result), nil
		},
	})
}

// f194HangTool never returns on its own: it proves the interrupt grace is
// bounded (a real hung tool must still be interrupted, and promptly).
func f194HangTool(release <-chan struct{}) tool.CoreTool {
	return tool.Build(tool.Spec{
		Name:       "hang",
		Schema:     map[string]any{"type": "object", "properties": map[string]any{}},
		ReadOnly:   func(json.RawMessage) bool { return false },
		Concurrent: func(json.RawMessage) bool { return false },
		Run: func(ctx context.Context, _ json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			<-ctx.Done()
			<-release
			return tool.Text("late"), nil
		},
	})
}

// f194ToolResult finds the tool_result the MODEL was handed for id, plus its
// is_error flag. This is the channel that matters: the model only learns the
// written ids through this block.
func f194ToolResult(t *testing.T, term *Terminal, id string) (text string, isError, found bool) {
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

// f194RunOneTool runs one tool turn under a 100ms wall-clock budget so the tool
// is in flight exactly when the deadline fires, and returns the terminal state
// plus the elapsed wall clock.
func f194RunOneTool(t *testing.T, tt tool.CoreTool) (*Terminal, time.Duration) {
	t.Helper()
	m := &scriptedModel{turns: [][]llm.StreamEvent{
		toolTurn("s1", tt.Name(), `{}`),
		textTurn("done"),
	}}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(tt),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		MaxDuration:    100 * time.Millisecond,
	}
	start := time.Now()
	done := make(chan *Terminal, 1)
	go func() { done <- drain(t, in, QueryDeps{CallModel: m.call}) }()
	select {
	case term := <-done:
		return term, time.Since(start)
	case <-time.After(5 * time.Second):
		t.Fatal("run never returned: the interrupt path lost its wall-clock bound")
		return nil, 0
	}
}

// RED before the fix / GREEN after: R193's shape. The tool's write landed, but
// only a few ms after the deadline. The model must receive the real result
// (with the ids) instead of a synthesized "tool execution interrupted".
func TestF194WriteCommittedJustAfterInterruptIsReported(t *testing.T) {
	term, _ := f194RunOneTool(t, f194Tool("write_assets", 5*time.Millisecond, "资产已写入 id=14294", false))
	// The run is still budget-terminated — the fix changes the RESULT, never the reason.
	if term.Reason != ReasonTimeout {
		t.Fatalf("reason=%v, want %v (a committed write must not turn a timeout into success)", term.Reason, ReasonTimeout)
	}
	text, isErr, found := f194ToolResult(t, term, "s1")
	if !found {
		t.Fatal("no tool_result reached the model")
	}
	if strings.Contains(text, "tool execution interrupted") {
		t.Fatalf("false negative (R193): the write landed 5ms after the interrupt but the model was told %q — it never learns the asset id and writes.Assets stays 0", text)
	}
	if !strings.Contains(text, "14294") {
		t.Fatalf("model got %q; want the tool's own result carrying the written id", text)
	}
	if isErr {
		t.Fatalf("model got a success as is_error=true: %q", text)
	}
}

// GREEN: a tool that is genuinely stuck must STILL be reported interrupted, and
// the wait must be bounded — the grace must never become "wait forever".
func TestF194HungToolStillReportedInterrupted(t *testing.T) {
	release := make(chan struct{})
	defer close(release)
	term, elapsed := f194RunOneTool(t, f194HangTool(release))
	if term.Reason != ReasonTimeout {
		t.Fatalf("reason=%v, want %v", term.Reason, ReasonTimeout)
	}
	text, isErr, found := f194ToolResult(t, term, "s1")
	if !found {
		t.Fatal("no tool_result reached the model")
	}
	if !strings.Contains(text, "tool execution interrupted") || !isErr {
		t.Fatalf("a genuinely hung tool must be reported as interrupted (is_error=true); got %q isErr=%v", text, isErr)
	}
	// 100ms budget + the bounded grace. Anything approaching the grace of a
	// settlement phase (~90s) means the grace leaked into an unbounded wait.
	if elapsed > 2*time.Second {
		t.Fatalf("hung tool took %v to be reported interrupted; the interrupt grace must be short and bounded", elapsed)
	}
}

// GREEN: the fix must never fabricate success. A tool that honours ctx and
// fails on cancellation keeps its own error text — the model must not be told
// the write succeeded.
func TestF194CancelledToolKeepsItsOwnError(t *testing.T) {
	term, _ := f194RunOneTool(t, f194Tool("write_assets", 0, "事务已回滚：context canceled", true))
	text, isErr, found := f194ToolResult(t, term, "s1")
	if !found {
		t.Fatal("no tool_result reached the model")
	}
	if !strings.Contains(text, "事务已回滚") || !isErr {
		t.Fatalf("cancelled tool's own failure must survive verbatim; got %q isErr=%v", text, isErr)
	}
}
// f194SideEffectTool performs a write that ignores ctx (exactly like
// insert_assets, whose handler takes `func(_ context.Context, ...)` and commits
// the asset rows before returning). It records completion on a mutex-guarded
// flag so the test can tell whether the write finished before Query returned.
func f194SideEffectTool(name string, delay time.Duration, done *atomic.Bool) tool.CoreTool {
	return tool.Build(tool.Spec{
		Name:       name,
		Schema:     map[string]any{"type": "object", "properties": map[string]any{}},
		ReadOnly:   func(json.RawMessage) bool { return false },
		Concurrent: func(json.RawMessage) bool { return false },
		Run: func(_ context.Context, _ json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			// Deliberately NOT observing ctx: this is the commit that R193 saw land
			// after the interrupt.
			time.Sleep(delay)
			done.Store(true)
			return tool.Text("资产已写入 id=14294"), nil
		},
	})
}

// GREEN: the write must be COMPLETE by the time Query returns. This is the
// counting half of R193: writes.Assets is incremented inside the tool handler,
// and the host reads it immediately after the run (worker.go:550). If the tool
// goroutine is still committing when Query returns, that read sees the old value
// and the log says "资产0" even though the rows are in the database.
func TestF194WriteCompletesBeforeQueryReturns(t *testing.T) {
	var done atomic.Bool
	// 130ms vs a 100ms budget: the deadline fires with the commit still in flight,
	// and the tool lands 30ms later — inside the grace, outside the old behaviour.
	term, _ := f194RunOneTool(t, f194SideEffectTool("write_assets", 130*time.Millisecond, &done))
	if !done.Load() {
		t.Fatal("the tool was still committing after Query returned: the host reads its write counters at that instant, so the write would be counted as 0 (R193's '资产0')")
	}
	if term.Reason != ReasonTimeout {
		t.Fatalf("reason=%v, want %v", term.Reason, ReasonTimeout)
	}
}
