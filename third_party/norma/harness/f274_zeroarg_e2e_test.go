package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/plan"
	"github.com/Autumn-27/norma/tool"
)

// F274 · end-to-end acceptance for F267 (R320).
//
// f267_zeroarg_test.go proves the discriminator with a synthetic probe tool. This
// file proves the SAME six scenarios against the PRODUCTION tools, wired the way
// the host wires them: the real TaskList (tool.NewTaskList), the real
// EnterPlanMode (plan.EnterTool with a live plan.Controller), the real TodoWrite
// (tool.TodoStore.Tool) and the real Bash. Each is wrapped in f274Probe, which
// counts executions and remembers the exact bytes the tool's Call received, so
// "executed" and "the empty stream was normalised to {}" are both observable.
//
// The stream shapes are the ones llm/openai.go actually produces:
//   - zero-arg tool  ⇒ SEToolUseStart + NO SEToolInputJSON (openai.go:685 drops
//     `arguments == ""`)
//   - real arguments ⇒ SEToolUseStart + SEToolInputJSON
//   - truncated      ⇒ SEToolUseStart + a SEToolInputJSON that is half-written JSON

// f274Probe wraps a production tool.
type f274Probe struct {
	real    tool.CoreTool
	execs   int
	lastRaw string
}

func (p *f274Probe) Name() string                { return p.real.Name() }
func (p *f274Probe) Description() string         { return p.real.Description() }
func (p *f274Probe) Prompt() string              { return p.real.Prompt() }
func (p *f274Probe) InputSchema() map[string]any { return p.real.InputSchema() }
func (p *f274Probe) IsReadOnly(in json.RawMessage) bool {
	return p.real.IsReadOnly(in)
}
func (p *f274Probe) IsConcurrencySafe(in json.RawMessage) bool {
	return p.real.IsConcurrencySafe(in)
}
func (p *f274Probe) CheckPermissions(ctx context.Context, in json.RawMessage, pc permission.Context) permission.Decision {
	return p.real.CheckPermissions(ctx, in, pc)
}
func (p *f274Probe) Call(ctx context.Context, in json.RawMessage, tc *tool.ToolContext) (tool.Result, error) {
	p.execs++
	p.lastRaw = string(in)
	return p.real.Call(ctx, in, tc)
}

// f274EmptyArgTurn is openai.go's exact event sequence for `arguments: ""`.
func f274EmptyArgTurn(id, name string) []llm.StreamEvent {
	return []llm.StreamEvent{
		{Type: llm.SEToolUseStart, ToolID: id, ToolName: name},
		{Type: llm.SEMessageDelta, StopReason: "tool_use"},
		{Type: llm.SEMessageStop},
	}
}

// f274Run drives one tool turn through the real Query loop and returns the
// tool_result the host saw (nil if none).
func f274Run(t *testing.T, in QueryInput, evs []llm.StreamEvent) (*llm.ContentBlock, *Terminal) {
	t.Helper()
	if in.WorkingDir == "" {
		in.WorkingDir = t.TempDir()
	}
	if in.PermissionMode == "" {
		in.PermissionMode = permission.ModeBypass
	}
	m := &scriptedModel{turns: [][]llm.StreamEvent{evs, textTurn("done")}}
	var results []llm.ContentBlock
	var term *Terminal
	for ev, err := range Query(context.Background(), in, QueryDeps{CallModel: m.call}) {
		if err != nil {
			t.Fatalf("event err: %v", err)
		}
		if ev.Kind == KindToolResult && ev.ToolResult != nil {
			results = append(results, *ev.ToolResult)
		}
		if ev.Kind == KindResult {
			term = ev.Terminal
		}
	}
	if term == nil {
		t.Fatal("no terminal event")
	}
	if len(results) == 0 {
		return nil, term
	}
	if len(results) != 1 {
		t.Fatalf("got %d tool_result(s), want exactly 1 (the host owes one per tool_use)", len(results))
	}
	return &results[0], term
}

// f274Tasks builds a real background-task Manager, which is what makes TaskList
// actually SUCCEED: runTaskList errors with "background tasks are not enabled"
// when ToolContext.Tasks is nil, and that error would mask the very distinction
// this file exists to prove. QueryInput.Tasks is the production wiring
// (harness/tools.go:132 copies it into ToolContext.Tasks).
func f274Tasks(t *testing.T) *tool.Manager {
	t.Helper()
	mgr, err := tool.NewManager("f274-e2e")
	if err != nil {
		t.Fatalf("task manager: %v", err)
	}
	return mgr
}

// TestF274Scenario1_TaskListEmptyStream — ① a zero-arg tool with arguments "".
func TestF274Scenario1_TaskListEmptyStream(t *testing.T) {
	probe := &f274Probe{real: tool.NewTaskList()}
	res, _ := f274Run(t, QueryInput{Tools: tool.NewRegistry(probe), Tasks: f274Tasks(t)},
		f274EmptyArgTurn("t1", "TaskList"))

	if probe.execs != 1 {
		t.Fatalf("① TaskList with arguments \"\" executed %d time(s), want 1 — the F267 P1 "+
			"(zero-arg tool permanently uncallable) is BACK", probe.execs)
	}
	if probe.lastRaw != "{}" {
		t.Fatalf("① TaskList received %q, want {} (canonical empty object)", probe.lastRaw)
	}
	if res == nil || res.IsError {
		t.Fatalf("① TaskList result reported as an error: %q", f274Text(res))
	}
	if got := f274Text(res); strings.Contains(got, "截断") {
		t.Fatalf("① TaskList was rejected as truncation: %q", got)
	}
	if got := f274Text(res); strings.Contains(got, "not enabled") {
		t.Fatalf("① the probe ran but without a task manager, so this proves nothing: %q", got)
	}
	t.Logf("① TaskList EXECUTED, tool saw %q, host result %q", probe.lastRaw, f274Text(res))
}

// TestF274Scenario2_TaskListExplicitEmptyObject — ② arguments "{}".
func TestF274Scenario2_TaskListExplicitEmptyObject(t *testing.T) {
	probe := &f274Probe{real: tool.NewTaskList()}
	res, _ := f274Run(t, QueryInput{Tools: tool.NewRegistry(probe), Tasks: f274Tasks(t)},
		toolTurn("t2", "TaskList", `{}`))

	if probe.execs != 1 {
		t.Fatalf("② TaskList with arguments %q executed %d time(s), want 1", "{}", probe.execs)
	}
	if res == nil || res.IsError {
		t.Fatalf("② explicit {} must succeed; got %q isErr=%v", f274Text(res), res != nil && res.IsError)
	}
	t.Logf("② TaskList EXECUTED with {}, host result %q", f274Text(res))
}

// TestF274Scenario3_EnterPlanModeEmptyStream — ③ the real EnterPlanMode, and the
// side effect that proves it truly ran (the controller enters plan mode).
func TestF274Scenario3_EnterPlanModeEmptyStream(t *testing.T) {
	ctrl := plan.NewController(permission.ModeBypass, permission.ModeAcceptEdits)
	enter := plan.EnterTool(ctrl)
	probe := &f274Probe{real: enter}

	res, _ := f274Run(t, QueryInput{Tools: tool.NewRegistry(probe)},
		f274EmptyArgTurn("t3", "EnterPlanMode"))

	if probe.execs != 1 {
		t.Fatalf("③ EnterPlanMode with arguments \"\" executed %d time(s), want 1", probe.execs)
	}
	if !ctrl.InPlan() {
		t.Fatal("③ EnterPlanMode was called but the controller did NOT enter plan mode — " +
			"the tool did not really run")
	}
	if res == nil || res.IsError {
		t.Fatalf("③ EnterPlanMode result reported as an error: %q", f274Text(res))
	}
	t.Logf("③ EnterPlanMode EXECUTED, InPlan()=%v, host result %q", ctrl.InPlan(), f274Text(res))
}

// TestF274Scenario4_TodoWriteRedLine — ④ TodoWrite (required:["todos"]) must be
// REJECTED on an empty stream and on "{}", and the list must be untouched.
func TestF274Scenario4_TodoWriteRedLine(t *testing.T) {
	for _, tc := range []struct {
		name string
		evs  []llm.StreamEvent
	}{
		{"empty_stream", f274EmptyArgTurn("t4", "TodoWrite")},
		{"explicit_empty_object", toolTurn("t4", "TodoWrite", `{}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := tool.NewTodoStore()
			real := store.Tool()
			// Seed through the production tool.
			if _, err := real.Call(context.Background(),
				json.RawMessage(`{"todos":[{"content":"keep me","status":"pending"},{"content":"and me","status":"in_progress"}]}`),
				&tool.ToolContext{}); err != nil {
				t.Fatalf("seed: %v", err)
			}
			if n := len(store.List()); n != 2 {
				t.Fatalf("seed failed: %d todos", n)
			}
			probe := &f274Probe{real: real}

			res, _ := f274Run(t, QueryInput{Tools: tool.NewRegistry(probe), Todos: store}, tc.evs)

			got := store.List()
			if len(got) != 2 {
				t.Fatalf("④ RED LINE BROKEN (%s): todo list has %d item(s), want 2 — an "+
					"empty-argument TodoWrite wiped the list. This is F254's original defect.",
					tc.name, len(got))
			}
			if got[0].Content != "keep me" || got[1].Content != "and me" {
				t.Fatalf("④ todo list contents changed: %v", got)
			}
			if res == nil || !res.IsError {
				t.Fatalf("④ required-argument tool with no arguments must be an error; got %q isErr=%v",
					f274Text(res), res != nil && res.IsError)
			}
			t.Logf("④ %s: rejected (%q), list intact (%d items), execs=%d",
				tc.name, f274Text(res), len(got), probe.execs)
		})
	}
}

// TestF274Scenario5_RealTruncation — ⑤ half-written JSON must never execute,
// even for a tool that DOES require a property (the destructive case).
func TestF274Scenario5_RealTruncation(t *testing.T) {
	probe := &f274Probe{real: tool.NewBash()}
	res, _ := f274Run(t, QueryInput{Tools: tool.NewRegistry(probe)},
		[]llm.StreamEvent{
			{Type: llm.SEToolUseStart, ToolID: "t5", ToolName: "Bash"},
			{Type: llm.SEToolInputJSON, Text: `{"command":"rm -rf /`},
			{Type: llm.SEMessageDelta, StopReason: "tool_use"},
			{Type: llm.SEMessageStop},
		})

	if probe.execs != 0 {
		t.Fatalf("⑤ truncated arguments were EXECUTED with %q — half-written JSON must never run",
			probe.lastRaw)
	}
	if res == nil || !res.IsError {
		t.Fatalf("⑤ truncated call must be an error; got %q", f274Text(res))
	}
	if got := f274Text(res); !strings.Contains(got, "截断") {
		t.Fatalf("⑤ result must name the truncation; got %q", got)
	}
	t.Logf("⑤ truncated '{\"command\":\"rm -rf /' rejected: %q", f274Text(res))
}

// TestF274Scenario6_NormalArgTool — ⑥ the ordinary path still works end to end.
func TestF274Scenario6_NormalArgTool(t *testing.T) {
	probe := &f274Probe{real: tool.NewBash()}
	res, _ := f274Run(t, QueryInput{Tools: tool.NewRegistry(probe)},
		toolTurn("t6", "Bash", `{"command":"echo f274-ok"}`))

	if probe.execs != 1 {
		t.Fatalf("⑥ normal Bash call executed %d time(s), want 1", probe.execs)
	}
	if probe.lastRaw != `{"command":"echo f274-ok"}` {
		t.Fatalf("⑥ Bash received %q, want the verbatim arguments", probe.lastRaw)
	}
	if res == nil || res.IsError {
		t.Fatalf("⑥ normal call must succeed; got %q isErr=%v", f274Text(res), res != nil && res.IsError)
	}
	if got := f274Text(res); !strings.Contains(got, "f274-ok") {
		t.Fatalf("⑥ Bash did not actually run: result %q", got)
	}
	t.Logf("⑥ Bash EXECUTED: %q", f274Text(res))
}

// TestF274SchemaPremises pins the schema facts the whole discriminator rests on,
// against the PRODUCTION tools rather than the test's own literals. If a future
// edit gives TaskList a required field (or drops TodoWrite's), the F267 fix would
// silently change behaviour for that tool — this test fails first.
func TestF274SchemaPremises(t *testing.T) {
	ctrl := plan.NewController(permission.ModeBypass, "")
	store := tool.NewTodoStore()
	for _, tc := range []struct {
		name     string
		tool     tool.CoreTool
		wantNoIn bool
	}{
		{"TaskList", tool.NewTaskList(), true},
		{"EnterPlanMode", plan.EnterTool(ctrl), true},
		{"TodoWrite", store.Tool(), false},
		{"Bash", tool.NewBash(), false},
	} {
		got := noInputSchema(tc.tool, true)
		if got != tc.wantNoIn {
			t.Errorf("%s: noInputSchema=%v, want %v (required=%v)",
				tc.name, got, tc.wantNoIn, tc.tool.InputSchema()["required"])
		}
		t.Logf("%s: noInputSchema=%v required=%v",
			tc.name, got, fmt.Sprintf("%v", tc.tool.InputSchema()["required"]))
	}
	// Fail closed: an unreadable/absent tool must never be treated as zero-arg.
	if noInputSchema(nil, false) {
		t.Error("noInputSchema(nil,false) must be false (fail closed)")
	}
}

func f274Text(b *llm.ContentBlock) string {
	if b == nil {
		return "<no tool_result>"
	}
	return f254Text(*b)
}
