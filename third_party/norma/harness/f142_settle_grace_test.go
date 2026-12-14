package harness

import (
	"context"
	"encoding/json"
	"iter"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

// F142 · the wrap-up phase must not lose its wall-clock bound.
//
// R87 measured the defect: on entering wrap-up the loop swapped toolCtx back to
// the deadline-free parent ctx ("wrap-up tools run live, bounded only by
// settleMaxTurns"), but settleTurn only advances after a tool call RETURNS. A
// settlement tool that never returns therefore pins the run forever, and the loop's
// maxLoopIterations backstop — checked between iterations — is never reached
// (R87 measured 8s+ past a 200ms budget, blocked in exec.finish).
//
// The tests below drive the *mechanism* rather than the wall clock: because the
// wrap-up grace is configurable, the bound is observable in microseconds and
// `hangs` proves the tool was genuinely interrupted instead of finishing on its
// own. A MaxDuration is always set so the MAIN phase is bounded (it is only bounded
// by MaxDuration) and the run actually reaches wrap-up.

// f142NewHangTool returns a registry holding "Hang", which blocks until its ctx is
// done and signals on the returned channel that it observed the cancellation. It
// never returns on its own — exactly the shape R87 reported. Non-concurrent, so it
// holds the executor exclusively.
//
// The signal is a channel rather than a flag because the interruption is observed
// by the tool's own goroutine AFTER the loop has already synthesized the
// interrupted result and returned: a plain flag would race the assertion. Tests
// await it with a bounded timeout (f142AwaitInterrupt) instead.
func f142NewHangTool() (*tool.Registry, chan struct{}) {
	hangs := make(chan struct{}, 4)
	ct := tool.Build(tool.Spec{
		Name:       "Hang",
		Schema:     map[string]any{"type": "object", "properties": map[string]any{}},
		ReadOnly:   func(json.RawMessage) bool { return false },
		Concurrent: func(json.RawMessage) bool { return false },
		Run: func(ctx context.Context, _ json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			<-ctx.Done()
			select {
			case hangs <- struct{}{}:
			default:
			}
			return tool.Errorf("interrupted"), nil
		},
	})
	return tool.NewRegistry(tool.NewBash(), ct), hangs
}

// f142SettleModel calls the hanging tool on EVERY turn, main and wrap-up alike.
type f142SettleModel struct{ calls int }

func (m *f142SettleModel) call(_ context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	m.calls++
	evs := toolTurn("c1", "Hang", `{}`)
	return func(yield func(llm.StreamEvent, error) bool) {
		for _, ev := range evs {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

// f142Run runs a query to its terminal event with a test-side guard, so a
// regression fails fast instead of hanging the suite.
type f142CallModel func(context.Context, llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error]

func f142Run(t *testing.T, in QueryInput, m f142CallModel, guard time.Duration) *Terminal {
	t.Helper()
	done := make(chan *Terminal, 1)
	go func() {
		var term *Terminal
		for ev, err := range Query(context.Background(), in, QueryDeps{CallModel: m}) {
			if err != nil {
				continue
			}
			if ev.Kind == KindResult {
				term = ev.Terminal
			}
		}
		done <- term
	}()
	select {
	case term := <-done:
		if term == nil {
			t.Fatal("no terminal event")
		}
		return term
	case <-time.After(guard):
		t.Fatalf("run never returned within %v: the wrap-up phase lost its wall-clock bound (R87 regression)", guard)
		return nil
	}
}

// f142AwaitInterrupt blocks until the hanging tool has observed its cancellation,
// so an assertion on the interrupt cannot race the run's own return.
func f142AwaitInterrupt(t *testing.T, hangs chan struct{}, msg string) {
	t.Helper()
	select {
	case <-hangs:
	case <-time.After(3 * time.Second):
		t.Fatal(msg)
	}
}

// GREEN (core fix): a settlement tool that hangs is interrupted at the wrap-up
// grace and the run returns with the reason it settled for, instead of blocking
// forever.
func TestF142WrapUpHangingToolIsBounded(t *testing.T) {
	reg, hangs := f142NewHangTool()
	m := &f142SettleModel{}
	in := QueryInput{
		Messages:    []llm.Message{llm.UserText("go")},
		Tools:       reg,
		MaxTurns:    6,
		MaxDuration: 100 * time.Millisecond, // bounds the MAIN phase → reaches wrap-up
		// The wrap-up grace must bound the phase that MaxDuration no longer covers.
		Settlement:     &Settlement{Prompt: "SETTLE", MaxTurns: 3, GraceBudget: 50 * time.Millisecond},
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
	}
	start := time.Now()
	term := f142Run(t, in, m.call, 10*time.Second)
	elapsed := time.Since(start)

	f142AwaitInterrupt(t, hangs, "the hanging tool was never interrupted; the grace was not exercised")
	// Wrap-up is a checkpoint, so the run reports WHY it settled — the MaxDuration
	// tool interrupt, hence ReasonTimeout — not Completed/AbortedTools.
	if term.Reason != ReasonTimeout {
		t.Fatalf("reason=%v, want %v (wrap-up keeps the settling reason)", term.Reason, ReasonTimeout)
	}
	if m.calls < 2 {
		t.Fatalf("model calls=%d; wrap-up never began", m.calls)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("wrap-up took %v; the grace must bound it", elapsed)
	}
}

// The DEFAULT grace (no GraceBudget configured — the production path) also bounds
// the phase. Slow (it waits out the real default), so it is opt-in via -short=false.
func TestF142DefaultGraceBoundsWrapUp(t *testing.T) {
	if testing.Short() {
		t.Skip("waits out the real default grace")
	}
	reg, hangs := f142NewHangTool()
	m := &f142SettleModel{}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          reg,
		MaxTurns:       6,
		MaxDuration:    100 * time.Millisecond,
		Settlement:     &Settlement{Prompt: "SETTLE", MaxTurns: 3}, // no GraceBudget → default
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
	}
	start := time.Now()
	term := f142Run(t, in, m.call, defaultSettleGrace+60*time.Second)
	elapsed := time.Since(start)

	f142AwaitInterrupt(t, hangs, "the hanging tool was never interrupted by the default grace")
	if term.Reason != ReasonTimeout {
		t.Fatalf("reason=%v, want %v", term.Reason, ReasonTimeout)
	}
	if elapsed > defaultSettleGrace+30*time.Second {
		t.Fatalf("wrap-up ran %v; the %v default grace must bound it", elapsed, defaultSettleGrace)
	}
}

// An already-expired grace must never hand tools a dead context (which would make
// them refuse work that could have completed) and must never let wrap-up start a
// model round it cannot bound: the run terminates immediately.
func TestF142ExpiredGraceStillTerminates(t *testing.T) {
	reg, hangs := f142NewHangTool()
	m := &f142SettleModel{}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          reg,
		MaxTurns:       6,
		MaxDuration:    100 * time.Millisecond,
		Settlement:     &Settlement{Prompt: "SETTLE", MaxTurns: 3, GraceBudget: time.Nanosecond},
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
	}
	term := f142Run(t, in, m.call, 10*time.Second)
	if term.Reason != ReasonTimeout {
		t.Fatalf("reason=%v, want %v", term.Reason, ReasonTimeout)
	}
	f142AwaitInterrupt(t, hangs, "the hanging tool was not interrupted")
}

// A grace larger than the wrap-up needs must NOT cut a healthy wrap-up: the run
// still delivers its final answer on the terminal event.
func TestF142HealthyWrapUpIsNotCutByGrace(t *testing.T) {
	m := &scriptedModel{turns: [][]llm.StreamEvent{
		toolTurn("a", "Bash", `{"command":"echo 1"}`), // turn 1 → hits MaxTurns=1
		textTurn("WRAPUP_FINAL_ANSWER"),               // wrap-up turn → natural stop
	}}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(tool.NewBash()),
		MaxTurns:       1,
		Settlement:     &Settlement{Prompt: "SETTLE", MaxTurns: 2, GraceBudget: 30 * time.Second},
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
	}
	term := drain(t, in, QueryDeps{CallModel: m.call})

	if term.Reason != ReasonMaxTurns {
		t.Fatalf("reason=%v, want %v", term.Reason, ReasonMaxTurns)
	}
	if term.Text != "WRAPUP_FINAL_ANSWER" {
		t.Fatalf("terminal text=%q; a normal wrap-up must still deliver its final answer", term.Text)
	}
}

// f142BashThenHangModel completes turn 1 with a fast tool and then hangs on every
// later turn — the shape needed to reach wrap-up when the run has NO MaxDuration.
type f142BashThenHangModel struct{ calls int }

func (m *f142BashThenHangModel) call(_ context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	m.calls++
	name := "Hang"
	if m.calls == 1 {
		name = "Bash"
	}
	evs := toolTurn("c1", name, `{"command":"echo 1"}`)
	return func(yield func(llm.StreamEvent, error) bool) {
		for _, ev := range evs {
			if !yield(ev, nil) {
				return
			}
		}
	}
}

// The production case with NO run-level budget at all: the engine's FINAL planner
// round runs with MaxDuration unlimited by design (taskClockFor(final) carries no
// deadline), so before this fix the wrap-up phase there had no wall-clock bound
// anywhere in the stack. Main phase = a fast tool (hits MaxTurns → wrap-up);
// wrap-up = the hanging tool.
func TestF142WrapUpBoundedWithNoRunBudgetAtAll(t *testing.T) {
	all, hangs := f142NewHangTool()

	m := &f142BashThenHangModel{}
	in := QueryInput{
		Messages: []llm.Message{llm.UserText("go")},
		Tools:    all,
		MaxTurns: 1, // 1 tool-turn, then wrap-up
		// MaxDuration intentionally 0 = unlimited, exactly like the final planner round.
		Settlement:     &Settlement{Prompt: "SETTLE", MaxTurns: 3, GraceBudget: 50 * time.Millisecond},
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
	}
	start := time.Now()
	term := f142Run(t, in, m.call, 10*time.Second)
	elapsed := time.Since(start)

	f142AwaitInterrupt(t, hangs, "the wrap-up tool was never interrupted; with no MaxDuration the grace is the only bound")
	if term.Reason != ReasonMaxTurns {
		t.Fatalf("reason=%v, want %v (MaxTurns hit → wrap-up keeps that reason)", term.Reason, ReasonMaxTurns)
	}
	if elapsed > 5*time.Second {
		t.Fatalf("wrap-up took %v; the grace must bound it", elapsed)
	}
}

// A PARENT-ctx cancellation during wrap-up must still abort hard (pause / planner
// kill / shutdown), not be softened into a checkpoint: the grace is derived from
// the parent, so parent cancellation still wins.
func TestF142ParentCancelDuringWrapUpStillAborts(t *testing.T) {
	reg, _ := f142NewHangTool()
	m := &f142SettleModel{}
	ctx, cancel := context.WithTimeout(context.Background(), 250*time.Millisecond)
	defer cancel()
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          reg,
		MaxDuration:    2 * time.Second, // long enough that the parent cancel is what fires
		MaxTurns:       6,
		Settlement:     &Settlement{Prompt: "SHOULD_NOT_CHECKPOINT", MaxTurns: 3, GraceBudget: 30 * time.Second},
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
	}
	var term *Terminal
	done := make(chan struct{})
	go func() {
		defer close(done)
		for ev, err := range Query(ctx, in, QueryDeps{CallModel: m.call}) {
			if err == nil && ev.Kind == KindResult {
				term = ev.Terminal
			}
		}
	}()
	select {
	case <-done:
	case <-time.After(10 * time.Second):
		t.Fatal("parent cancellation during wrap-up did not terminate the run")
	}
	if term == nil {
		t.Fatal("no terminal event")
	}
	if term.Reason != ReasonAbortedTools && term.Reason != ReasonAbortedStreaming {
		t.Fatalf("reason=%v; a parent cancel during wrap-up must abort, not checkpoint", term.Reason)
	}
	for _, msg := range term.Messages {
		for _, c := range msg.Content {
			if c.Text == "SHOULD_NOT_CHECKPOINT" {
				t.Fatal("parent cancel must not enter wrap-up")
			}
		}
	}
}
