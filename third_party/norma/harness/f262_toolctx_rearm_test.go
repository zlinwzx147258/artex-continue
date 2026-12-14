package harness

// F262/R317 — `stopTool()` is irreversible and F254's abandonment path can be
// followed by a `continue`.
//
// The mechanism, exactly as it stood before this fix:
//
//	query.go run()      l.stopTool is assigned ONCE (only when MaxDuration > 0) and
//	                    never reset for the life of the run;
//	streamErr branch    drainAbandonedExec(...) calls l.stopTool() to interrupt the
//	                    in-flight tools — a cancelled context cannot be revived;
//	reactive compact    ... then `continue`s so the SAME run makes another attempt
//	                    against a toolCtx that is now permanently dead;
//	streaming.go:161    processQueue's F200 gate returns early when
//	                    e.toolCtx.Err() != nil, so EVERY tool of every later round
//	                    is refused and synthesized as "interrupted".
//
// The model therefore gets a whole retried turn in which no tool can ever run, and
// the transcript says the tools were interrupted although nothing was tried. Old
// code never continued after a finish(), so this combination is new with F254.
//
// Repairing l.stopTool alone is not enough (R317's option C): the DEAD CONTEXT is
// what the gate reads, so run() re-arms it through bindToolDeadline() before the
// retry. The deadline stays absolute, so a retry cannot buy extra wall clock.
//
// RED before the fix, GREEN after:
//   - ① the tool of the round AFTER reactive compact never executes;
//   - ② an ordinary run is unchanged;
//   - ③ a real parent abort still ends the run.

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

var errF262Overflow = errors.New("f262: prompt too long (context overflow)")

// f262Tool is a tool whose execution is observable. block, when non-nil, keeps it
// in flight until the context dies (the shape drainAbandonedExec interrupts).
type f262Tool struct {
	name  string
	execs atomic.Int32
	block chan struct{}
}

func (t *f262Tool) Name() string        { return t.name }
func (t *f262Tool) Description() string { return t.name }
func (t *f262Tool) Prompt() string      { return "" }
func (t *f262Tool) InputSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (t *f262Tool) IsReadOnly(json.RawMessage) bool        { return false }
func (t *f262Tool) IsConcurrencySafe(json.RawMessage) bool { return false }
func (t *f262Tool) CheckPermissions(context.Context, json.RawMessage, permission.Context) permission.Decision {
	return permission.Allowed()
}

func (t *f262Tool) Call(ctx context.Context, _ json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
	t.execs.Add(1)
	if t.block != nil {
		select {
		case <-t.block:
		case <-ctx.Done():
			return tool.Text("ctx cancelled"), ctx.Err()
		}
	}
	return tool.Text("PLAIN-EXECUTED"), nil
}

// f262OverflowCompactor reports overflow for errF262Overflow and "compacts" once,
// so the loop takes the reactive retry branch exactly once.
type f262OverflowCompactor struct {
	reactives int
}

func (c *f262OverflowCompactor) Pre(_ context.Context, msgs []llm.Message, _ int) []llm.Message {
	return msgs
}
func (c *f262OverflowCompactor) Reactive(_ context.Context, msgs []llm.Message) ([]llm.Message, bool) {
	c.reactives++
	return msgs, true
}
func (c *f262OverflowCompactor) IsOverflow(err error) bool { return errors.Is(err, errF262Overflow) }

func f262ToolTurn(id, name, input string) []llm.StreamEvent {
	return []llm.StreamEvent{
		{Type: llm.SEToolUseStart, ToolID: id, ToolName: name},
		{Type: llm.SEToolInputJSON, Text: input},
		{Type: llm.SEMessageDelta, StopReason: "tool_use"},
		{Type: llm.SEMessageStop},
	}
}

// f262OverflowModel emits the tool_use of turn 1, waits until the test proves the
// tool is in flight, then fails the stream with the overflow error (the production
// shape: the tool already started when the provider reported prompt-too-long).
// Later turns behave normally.
func f262OverflowModel(gate <-chan struct{}) func(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	var calls atomic.Int32
	return func(_ context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
		n := calls.Add(1)
		return func(yield func(llm.StreamEvent, error) bool) {
			switch n {
			case 1:
				for _, ev := range f262ToolTurn("c1", "f262_block", `{}`) {
					if !yield(ev, nil) {
						return
					}
				}
				if gate != nil {
					<-gate
				}
				yield(llm.StreamEvent{}, errF262Overflow) // overflow AFTER the tool started
			case 2:
				for _, ev := range f262ToolTurn("c2", "f262_plain", `{}`) {
					if !yield(ev, nil) {
						return
					}
				}
			default:
				for _, ev := range textTurn("done") {
					if !yield(ev, nil) {
						return
					}
				}
			}
		}
	}
}

// f262Drain runs a query on ctx and collects result blocks per tool id.
func f262Drain(t *testing.T, ctx context.Context, in QueryInput, deps QueryDeps) (*Terminal, map[string]llm.ContentBlock) {
	t.Helper()
	var term *Terminal
	results := map[string]llm.ContentBlock{}
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev, err := range Query(ctx, in, deps) {
			if err != nil {
				t.Errorf("event err: %v", err)
				return
			}
			switch ev.Kind {
			case KindToolResult:
				if ev.ToolResult != nil {
					results[ev.ToolResult.ToolUseID] = *ev.ToolResult
				}
			case KindResult:
				term = ev.Terminal
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(15 * time.Second):
		t.Fatal("run never returned (the abandonment path lost its wall-clock bound)")
	}
	if term == nil {
		t.Fatal("no terminal event")
	}
	return term, results
}

func f262Text(b llm.ContentBlock) string {
	if len(b.Content) > 0 {
		return b.Content[0].Text
	}
	return ""
}

// TestF262ReactiveCompactRetryStartsToolsAgain is ① RED/GREEN.
//
// Before the fix: drainAbandonedExec cancelled the only toolCtx, reactive compact
// continued, and the F200 gate refused c2 for the rest of the run.
func TestF262ReactiveCompactRetryStartsToolsAgain(t *testing.T) {
	blocker := &f262Tool{name: "f262_block", block: make(chan struct{})}
	plain := &f262Tool{name: "f262_plain"}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(blocker, plain),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		// MaxDuration > 0 is the ONLY shape that creates l.stopTool at all — and
		// therefore the only shape in which the defect is reachable.
		MaxDuration: 30 * time.Second,
		Compactor:   &f262OverflowCompactor{},
	}
	// Hold the stream open until the blocking tool has provably STARTED, so the
	// premise ("a tool was in flight when the transport died") is deterministic.
	gate := make(chan struct{})
	go func() {
		defer close(gate)
		deadline := time.Now().Add(5 * time.Second)
		for blocker.execs.Load() == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
	}()

	term, results := f262Drain(t, context.Background(), in, QueryDeps{CallModel: f262OverflowModel(gate)})

	if n := blocker.execs.Load(); n != 1 {
		t.Fatalf("premise broken: blocking tool ran %d times, want 1", n)
	}
	// The retried round must actually reach the tool. This is the whole defect.
	if n := plain.execs.Load(); n != 1 {
		t.Fatalf("R317: the tool of the round AFTER reactive compact ran %d times, want 1 — "+
			"l.stopTool() cancelled toolCtx for good and F200's processQueue gate then refuses "+
			"every later tool, so the retried turn is synthesized as interrupted without being tried", n)
	}
	res, ok := results["c2"]
	if !ok {
		t.Fatal("no tool_result for c2 (the retried round's call)")
	}
	if got := f262Text(res); !strings.Contains(got, "PLAIN-EXECUTED") || res.IsError {
		t.Fatalf("c2 must carry its own real result, got %q isErr=%v", got, res.IsError)
	}
	if term.Reason != ReasonCompleted {
		t.Fatalf("reason=%v, want %v (the retry recovers, then the run completes)", term.Reason, ReasonCompleted)
	}
}

// TestF262OrdinaryRunUnchanged is ②: no stream error, so no abandonment, so the
// re-arm path is never taken and behaviour is exactly the pre-F262 behaviour.
func TestF262OrdinaryRunUnchanged(t *testing.T) {
	plain := &f262Tool{name: "f262_plain"}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(plain),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		MaxDuration:    30 * time.Second,
	}
	m := &scriptedModel{turns: [][]llm.StreamEvent{
		f262ToolTurn("c1", "f262_plain", `{}`),
		textTurn("done"),
	}}
	term, results := f262Drain(t, context.Background(), in, QueryDeps{CallModel: m.call})
	if term.Reason != ReasonCompleted || term.Text != "done" {
		t.Fatalf("terminal=%v/%q", term.Reason, term.Text)
	}
	if plain.execs.Load() != 1 {
		t.Fatalf("tool ran %d times, want 1", plain.execs.Load())
	}
	if got := f262Text(results["c1"]); !strings.Contains(got, "PLAIN-EXECUTED") {
		t.Fatalf("result=%q", got)
	}
}

// TestF262ParentAbortStillReturns is ③: a DEAD PARENT is a real abort, never a
// retry. The re-arm must not resurrect a cancelled run: l.ctx is checked first and
// bindToolDeadline derives from l.ctx, so a cancelled parent keeps toolCtx dead.
func TestF262ParentAbortStillReturns(t *testing.T) {
	blocker := &f262Tool{name: "f262_block", block: make(chan struct{})}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(blocker),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		MaxDuration:    30 * time.Second,
		Compactor:      &f262OverflowCompactor{},
	}
	ctx, cancel := context.WithCancel(context.Background())
	gate := make(chan struct{})
	go func() {
		defer close(gate)
		deadline := time.Now().Add(5 * time.Second)
		for blocker.execs.Load() == 0 && time.Now().Before(deadline) {
			time.Sleep(time.Millisecond)
		}
	}()

	// The model reports overflow AND the parent is cancelled in the same window;
	// the loop must abort rather than retry.
	model := func(_ context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
		return func(yield func(llm.StreamEvent, error) bool) {
			for _, ev := range f262ToolTurn("c1", "f262_block", `{}`) {
				if !yield(ev, nil) {
					return
				}
			}
			<-gate
			cancel()
			yield(llm.StreamEvent{}, errF262Overflow)
		}
	}
	term, _ := f262Drain(t, ctx, in, QueryDeps{CallModel: model})
	if term.Reason != ReasonAbortedStreaming {
		t.Fatalf("reason=%v, want %v — a cancelled parent must abort, not retry", term.Reason, ReasonAbortedStreaming)
	}
}
