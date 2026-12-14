package harness

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

// F267 · R320's zero-argument-tool regression: a P1 that made TaskList and
// EnterPlanMode permanently uncallable.
//
// The four-step chain, each link verified:
//
//  1. llm/openai.go:685 drops an EMPTY argument string —
//     `if tc.Function.Arguments != "" { evs = append(... SEToolInputJSON ...) }`
//     — so a zero-arg tool's call streams a SEToolUseStart and NO input event.
//  2. tool/tasklist.go:15 declares TaskList as `properties: {}`; plan/plan.go:86
//     does the same for EnterPlanMode. The model sends `arguments: ""`.
//  3. finalizeTool sees curInput == "" ⇒ raw == "" and, since F254/R312, treats
//     raw=="" as "the model was cut off mid-arguments" ⇒ addInvalidToolUse ⇒
//     incompleteToolInput, and NEVER executes.
//  4. Net effect: a legal call to a no-argument tool is rejected as truncation,
//     every time, for every zero-arg tool.
//
// The fix discriminates by TOOL SCHEMA, not by the raw string: an empty stream
// is legal iff the tool declares no required property. F254's target (TodoWrite
// requires `todos`, so a truncated `{...` or a bare `{}` must NOT run) is kept.

// f267EchoTool is a probe tool whose schema is controllable, so the tests can
// pose as TaskList (no required), TodoWrite (required) or Bash (required).
type f267EchoTool struct {
	name     string
	schema   map[string]any
	execs    int
	lastRaw  string
	readOnly bool
}

func (t *f267EchoTool) Name() string        { return t.name }
func (t *f267EchoTool) Description() string { return t.name }
func (t *f267EchoTool) Prompt() string      { return "" }
func (t *f267EchoTool) InputSchema() map[string]any {
	if t.schema != nil {
		return t.schema
	}
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (t *f267EchoTool) IsReadOnly(json.RawMessage) bool        { return t.readOnly }
func (t *f267EchoTool) IsConcurrencySafe(json.RawMessage) bool { return false }
func (t *f267EchoTool) CheckPermissions(context.Context, json.RawMessage, permission.Context) permission.Decision {
	return permission.Allowed()
}
func (t *f267EchoTool) Call(_ context.Context, in json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
	t.execs++
	t.lastRaw = string(in)
	return tool.Text("EXECUTED:" + t.name), nil
}

// f267Run executes one model turn (the given tool_use events, then the turn
// ends) plus a closing text turn, and returns the results the HOST saw for the
// call plus the recorded transcript's tool_result for the same id.
func f267Run(t *testing.T, tl *f267EchoTool, evs []llm.StreamEvent) (hostResults []llm.ContentBlock, term *Terminal) {
	t.Helper()
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(tl),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
	}
	m := &scriptedModel{turns: [][]llm.StreamEvent{evs, textTurn("done")}}
	for ev, err := range Query(context.Background(), in, QueryDeps{CallModel: m.call}) {
		if err != nil {
			t.Fatalf("event err: %v", err)
		}
		if ev.Kind == KindToolResult && ev.ToolResult != nil {
			hostResults = append(hostResults, *ev.ToolResult)
		}
		if ev.Kind == KindResult {
			term = ev.Terminal
		}
	}
	if term == nil {
		t.Fatal("no terminal event")
	}
	return hostResults, term
}

// zeroArgTurn is the EXACT event sequence llm/openai.go produces for a zero-arg
// tool: SEToolUseStart with arguments == "", and therefore NO SEToolInputJSON.
func zeroArgTurn(id, name string) []llm.StreamEvent {
	return []llm.StreamEvent{
		{Type: llm.SEToolUseStart, ToolID: id, ToolName: name},
		{Type: llm.SEMessageDelta, StopReason: "tool_use"},
		{Type: llm.SEMessageStop},
	}
}

// Scenario 1 & 3 · RED before the fix: a zero-arg tool whose arguments stream is
// empty (openai's real shape) was rejected as "参数截断" and never ran.
// GREEN after: it executes.
func TestF267ZeroArgToolExecutesWithEmptyArguments(t *testing.T) {
	for _, tc := range []struct {
		name   string
		schema map[string]any
	}{
		// TaskList (tool/tasklist.go:15) — the production tool that broke.
		{"TaskList", map[string]any{"type": "object", "properties": map[string]any{}}},
		// EnterPlanMode (plan/plan.go:86) — same `properties: {}` shape.
		{"EnterPlanMode", map[string]any{"type": "object", "properties": map[string]any{}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			tl := &f267EchoTool{name: tc.name, schema: tc.schema}
			results, _ := f267Run(t, tl, zeroArgTurn("c1", tc.name))

			if tl.execs != 1 {
				t.Fatalf("premise/fix: zero-arg tool %s executed %d time(s), want exactly 1 — "+
					"an EMPTY argument stream from a schema with no required property is a LEGAL "+
					"empty call (openai.go:685 sends no SEToolInputJSON for arguments \"\"), "+
					"not a truncated one (R320)", tc.name, tl.execs)
			}
			if len(results) != 1 {
				t.Fatalf("got %d tool_result(s), want exactly 1", len(results))
			}
			if results[0].IsError {
				t.Fatalf("zero-arg call reported as an error: %q — this is the P1 "+
					"(TaskList/EnterPlanMode became uncallable)", f254Text(results[0]))
			}
			if got := f254Text(results[0]); !strings.Contains(got, "EXECUTED") {
				t.Fatalf("tool result %q is not the tool's own output", got)
			}
			// The executed input must be the canonical empty object, not a blank.
			if tl.lastRaw != "{}" {
				t.Fatalf("tool received input %q, want {} (the non-stream decoder's own "+
					"normalisation for empty arguments)", tl.lastRaw)
			}
		})
	}
}

// Scenario 2 · a zero-arg tool that DOES stream an explicit "{}" (Anthropic-style
// input_json_delta) must also execute — before and after the fix. This is the
// control that proves the fix did not narrow the working path.
func TestF267ZeroArgToolExecutesWithExplicitEmptyObject(t *testing.T) {
	tl := &f267EchoTool{name: "TaskList"}
	results, _ := f267Run(t, tl, toolTurn("c1", "TaskList", `{}`))

	if tl.execs != 1 {
		t.Fatalf("explicit {} for a zero-arg tool executed %d time(s), want 1", tl.execs)
	}
	if len(results) != 1 || results[0].IsError {
		t.Fatalf("explicit {} must succeed; got %d result(s) isErr=%v", len(results), len(results) > 0 && results[0].IsError)
	}
}

// Scenario 4 · F254's target, still enforced: a HALF-written argument stream
// must never execute, whatever the schema says. A tool with no required fields
// is NOT a licence to run truncated JSON.
func TestF267TruncatedArgumentsStillRejectedForZeroArgTool(t *testing.T) {
	tl := &f267EchoTool{name: "TaskList"}
	results, _ := f267Run(t, tl, []llm.StreamEvent{
		{Type: llm.SEToolUseStart, ToolID: "c1", ToolName: "TaskList"},
		{Type: llm.SEToolInputJSON, Text: `{"command":"rm -rf /`},
		{Type: llm.SEMessageDelta, StopReason: "tool_use"},
		{Type: llm.SEMessageStop},
	})

	if tl.execs != 0 {
		t.Fatalf("truncated arguments were EXECUTED %d time(s) with input %q — even for a "+
			"zero-arg schema, half-written JSON is a truncated call (F254/R312)", tl.execs, tl.lastRaw)
	}
	if len(results) != 1 {
		t.Fatalf("truncated call got %d tool_result(s), want exactly 1 (the host still owes a pair)", len(results))
	}
	if !results[0].IsError || !strings.Contains(f254Text(results[0]), "截断") {
		t.Fatalf("truncated call must be reported as the truncation error; got %q isErr=%v",
			f254Text(results[0]), results[0].IsError)
	}
}

// Scenario 5 · a normal tool with arguments is untouched.
func TestF267ArgToolUnaffected(t *testing.T) {
	tl := &f267EchoTool{name: "Bash", schema: map[string]any{
		"type":       "object",
		"properties": map[string]any{"command": map[string]any{"type": "string"}},
		"required":   []any{"command"},
	}}
	results, _ := f267Run(t, tl, toolTurn("c1", "Bash", `{"command":"ls"}`))

	if tl.execs != 1 || tl.lastRaw != `{"command":"ls"}` {
		t.Fatalf("normal call execs=%d input=%q, want 1 and the verbatim arguments", tl.execs, tl.lastRaw)
	}
	if len(results) != 1 || results[0].IsError {
		t.Fatalf("normal call must succeed; got %d result(s)", len(results))
	}
}

// Scenario 6 · THE KEY DISTINCTION (R320's "影响面比原 TodoWrite 问题更广" asks
// for exactly this): a tool WITH a required property must still reject an empty
// argument stream and a bare "{}".
//
//	TaskList  properties:{}            ⇒ empty is legal  (tests above)
//	TodoWrite required:["todos"]       ⇒ empty is TRUNCATION, never executed
//
// TodoWrite replaces the whole list, so executing it with no `todos` silently
// wipes the list — the exact defect F254 was introduced to stop. The fix must
// not reopen it while unblocking TaskList.
func TestF267RequiredToolStillRejectsEmptyArguments(t *testing.T) {
	todoSchema := map[string]any{
		"type": "object",
		"properties": map[string]any{
			"todos": map[string]any{"type": "array", "items": map[string]any{"type": "object"}},
		},
		"required": []any{"todos"},
	}
	for _, tc := range []struct {
		name string
		evs  []llm.StreamEvent
	}{
		// (a) the openai zero-arg shape applied to a tool that NEEDS arguments:
		// no input event at all. Indistinguishable from truncation ⇒ reject.
		{"empty_stream", zeroArgTurn("c1", "TodoWrite")},
		// (b) an explicit empty object: legal JSON, but missing `todos`.
		// Schema validation would reject it anyway; it must reach validation as a
		// REAL call rather than being pre-empted — but it must NOT be recorded as
		// a successful list replacement. Assert on the observable outcome: the
		// store is untouched and the result is an error.
		{"explicit_empty_object", toolTurn("c1", "TodoWrite", `{}`)},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := tool.NewTodoStore()
			real := store.Tool()
			// Seed through the production path (the store has no exported setter).
			if _, err := real.Call(context.Background(),
				json.RawMessage(`{"todos":[{"content":"keep me","status":"pending"}]}`),
				&tool.ToolContext{}); err != nil {
				t.Fatalf("seed: %v", err)
			}
			if n := len(store.List()); n != 1 {
				t.Fatalf("seed failed: %d todos", n)
			}

			tl := &f267EchoTool{name: "TodoWrite", schema: todoSchema}
			// Registry needs the real TodoWrite so the schema/validation path is
			// genuinely exercised; wrap it to observe execution.
			reg := tool.NewRegistry(&f267TodoProbe{real: real, probe: tl})

			results := f267RunWith(t, reg, tc.evs, nil)

			if got := store.List(); len(got) != 1 || got[0].Content != "keep me" {
				t.Fatalf("todo list was MODIFIED by an empty-argument call: %v — "+
					"TodoWrite replaces the whole list, so executing it without `todos` "+
					"wipes it (F254's original defect, which this fix must not reopen)", got)
			}
			if len(results) != 1 {
				t.Fatalf("got %d tool_result(s), want exactly 1", len(results))
			}
			if !results[0].IsError {
				t.Fatalf("a required-argument tool called with no arguments must be an error; got %q",
					f254Text(results[0]))
			}
		})
	}
}

// f267TodoProbe wraps the real TodoWrite tool (so InputSchema/validation are the
// production ones) and records that Call was reached.
type f267TodoProbe struct {
	real  tool.CoreTool
	probe *f267EchoTool
}

func (p *f267TodoProbe) Name() string                       { return p.real.Name() }
func (p *f267TodoProbe) Description() string                { return p.real.Description() }
func (p *f267TodoProbe) Prompt() string                     { return p.real.Prompt() }
func (p *f267TodoProbe) InputSchema() map[string]any        { return p.real.InputSchema() }
func (p *f267TodoProbe) IsReadOnly(in json.RawMessage) bool { return p.real.IsReadOnly(in) }
func (p *f267TodoProbe) IsConcurrencySafe(in json.RawMessage) bool {
	return p.real.IsConcurrencySafe(in)
}
func (p *f267TodoProbe) CheckPermissions(ctx context.Context, in json.RawMessage, pc permission.Context) permission.Decision {
	return p.real.CheckPermissions(ctx, in, pc)
}
func (p *f267TodoProbe) Call(ctx context.Context, in json.RawMessage, tc *tool.ToolContext) (tool.Result, error) {
	p.probe.execs++
	p.probe.lastRaw = string(in)
	return p.real.Call(ctx, in, tc)
}

// f267RunWith is f267Run against an arbitrary registry.
func f267RunWith(t *testing.T, reg *tool.Registry, evs []llm.StreamEvent, _ any) []llm.ContentBlock {
	t.Helper()
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          reg,
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
	}
	m := &scriptedModel{turns: [][]llm.StreamEvent{evs, textTurn("done")}}
	var results []llm.ContentBlock
	for ev, err := range Query(context.Background(), in, QueryDeps{CallModel: m.call}) {
		if err != nil {
			t.Fatalf("event err: %v", err)
		}
		if ev.Kind == KindToolResult && ev.ToolResult != nil {
			results = append(results, *ev.ToolResult)
		}
	}
	return results
}
