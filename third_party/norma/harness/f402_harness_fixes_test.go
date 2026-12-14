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

	"github.com/Autumn-27/norma/hook"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

// TestF402NoDoubleYieldPanicInAwaitInterruptGrace verifies NC-06: when a
// consumer breaks out of Query's range loop during awaitInterruptGrace (while
// another tool is still in flight), finish() must NOT invoke drainSynthetic()
// and panic Go's iter.Seq2 runtime.
func TestF402NoDoubleYieldPanicInAwaitInterruptGrace(t *testing.T) {
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()

	t1Started := make(chan struct{})
	t2Started := make(chan struct{})
	t1Release := make(chan struct{})
	t2Release := make(chan struct{})
	defer close(t2Release)

	t1 := tool.Build(tool.Spec{
		Name:       "t1_fast_commit",
		Concurrent: func(json.RawMessage) bool { return true },
		Schema:     map[string]any{"type": "object", "properties": map[string]any{}},
		Permissions: func(context.Context, json.RawMessage, permission.Context) permission.Decision {
			return permission.Allowed()
		},
		Run: func(_ context.Context, _ json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			close(t1Started)
			<-t1Release
			return tool.Text("t1-committed"), nil
		},
	})
	t2 := tool.Build(tool.Spec{
		Name:       "t2_stuck",
		Concurrent: func(json.RawMessage) bool { return true },
		Schema:     map[string]any{"type": "object", "properties": map[string]any{}},
		Permissions: func(context.Context, json.RawMessage, permission.Context) permission.Decision {
			return permission.Allowed()
		},
		Run: func(_ context.Context, _ json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			close(t2Started)
			<-t2Release
			return tool.Text("t2-late"), nil
		},
	})

	model := func(_ context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
		return func(yield func(llm.StreamEvent, error) bool) {
			for _, ev := range []llm.StreamEvent{
				{Type: llm.SEToolUseStart, ToolID: "c1", ToolName: "t1_fast_commit"},
				{Type: llm.SEToolInputJSON, Text: `{}`},
				{Type: llm.SEToolUseStart, ToolID: "c2", ToolName: "t2_stuck"},
				{Type: llm.SEToolInputJSON, Text: `{}`},
				{Type: llm.SEMessageDelta, StopReason: "tool_use"},
				{Type: llm.SEMessageStop},
			} {
				if !yield(ev, nil) {
					return
				}
			}
		}
	}

	// Once both tools are running, cancel parent ctx so finish() enters
	// awaitInterruptGrace(), then release t1 so awaitInterruptGrace drains t1's
	// KindToolResult while t2 is still running.
	go func() {
		<-t1Started
		<-t2Started
		cancel()
		time.Sleep(15 * time.Millisecond)
		close(t1Release)
	}()

	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(t1, t2),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
	}

	sawResult := false
	for ev, err := range Query(ctx, in, QueryDeps{CallModel: model}) {
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if ev.Kind == KindToolResult {
			sawResult = true
			break // consumer stops during awaitInterruptGrace!
		}
	}
	if !sawResult {
		t.Fatal("expected to observe t1's KindToolResult before breaking")
	}
}

// TestF402NoDoubleYieldPanicInDrainAbandonedExec verifies NC-06: when a
// consumer breaks during drainAbandonedExec on a stream error, Query must NOT
// panic with double-yield AND must NOT waste a Compactor.Reactive call.
func TestF402NoDoubleYieldPanicInDrainAbandonedExec(t *testing.T) {
	t1Done := make(chan struct{})
	t2Started := make(chan struct{})
	t2Release := make(chan struct{})
	defer close(t2Release)

	t1 := tool.Build(tool.Spec{
		Name:       "t1_done",
		Concurrent: func(json.RawMessage) bool { return true },
		Schema:     map[string]any{"type": "object", "properties": map[string]any{}},
		Permissions: func(context.Context, json.RawMessage, permission.Context) permission.Decision {
			return permission.Allowed()
		},
		Run: func(_ context.Context, _ json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			defer close(t1Done)
			return tool.Text("ok"), nil
		},
	})
	t2 := tool.Build(tool.Spec{
		Name:       "t2_hang",
		Concurrent: func(json.RawMessage) bool { return true },
		Schema:     map[string]any{"type": "object", "properties": map[string]any{}},
		Permissions: func(context.Context, json.RawMessage, permission.Context) permission.Decision {
			return permission.Allowed()
		},
		Run: func(_ context.Context, _ json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			close(t2Started)
			<-t2Release
			return tool.Text("late"), nil
		},
	})

	compactor := &f262OverflowCompactor{}
	model := func(_ context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
		return func(yield func(llm.StreamEvent, error) bool) {
			for _, ev := range []llm.StreamEvent{
				{Type: llm.SEToolUseStart, ToolID: "c1", ToolName: "t1_done"},
				{Type: llm.SEToolInputJSON, Text: `{}`},
				{Type: llm.SEToolUseStart, ToolID: "c2", ToolName: "t2_hang"},
				{Type: llm.SEToolInputJSON, Text: `{}`},
				{Type: llm.SEMessageDelta, StopReason: "tool_use"},
			} {
				if !yield(ev, nil) {
					return
				}
			}
			<-t1Done
			<-t2Started
			yield(llm.StreamEvent{}, errF262Overflow)
		}
	}

	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(t1, t2),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		MaxDuration:    10 * time.Second,
		Compactor:      compactor,
	}

	sawResult := false
	for ev, err := range Query(context.Background(), in, QueryDeps{CallModel: model}) {
		if err != nil {
			t.Fatalf("unexpected err: %v", err)
		}
		if ev.Kind == KindToolResult {
			sawResult = true
			break // consumer stops during drainAbandonedExec!
		}
	}
	if !sawResult {
		t.Fatal("expected KindToolResult before breaking")
	}
	if compactor.reactives != 0 {
		t.Fatalf("NC-06: Compactor.Reactive ran %d times after consumer already stopped", compactor.reactives)
	}
}

// TestF402ExecOneUsesSnapshottedToolCtx verifies NC-07: an abandoned tool
// goroutine from Turn 1 that enters t.Call AFTER the loop has already swapped
// l.toolCtx for Turn 2 (settlement / retry) must still receive Turn 1's own
// snapshotted (cancelled) e.toolCtx, never Turn 2's live l.toolCtx.
func TestF402ExecOneUsesSnapshottedToolCtx(t *testing.T) {
	t1InHook := make(chan struct{})
	releaseT1 := make(chan struct{})
	t1CtxErrCh := make(chan error, 1)

	t1 := tool.Build(tool.Spec{
		Name:   "delayed_tool",
		Schema: map[string]any{"type": "object", "properties": map[string]any{}},
		Permissions: func(context.Context, json.RawMessage, permission.Context) permission.Decision {
			return permission.Allowed()
		},
		Run: func(ctx context.Context, _ json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			t1CtxErrCh <- ctx.Err()
			return tool.Text("late-ran"), nil
		},
	})
	wb := tool.Build(tool.Spec{
		Name:   "wb_tool",
		Schema: map[string]any{"type": "object", "properties": map[string]any{}},
		Permissions: func(context.Context, json.RawMessage, permission.Context) permission.Decision {
			return permission.Allowed()
		},
		Run: func(ctx context.Context, _ json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			// Turn 2 (settlement) is now live with a fresh l.toolCtx; release
			// Turn 1's abandoned tool goroutine from PreToolUse so it enters t.Call now.
			close(releaseT1)
			return tool.Text("wb-ok"), nil
		},
	})

	hooks := hook.NewRegistry().On(hook.PreToolUse, func(_ context.Context, ev hook.Event) hook.Result {
		if ev.ToolName == "delayed_tool" {
			close(t1InHook)
			<-releaseT1
		}
		return hook.Result{}
	})

	var turn atomic.Int32
	model := func(_ context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
		n := turn.Add(1)
		return func(yield func(llm.StreamEvent, error) bool) {
			switch n {
			case 1:
				for _, ev := range f262ToolTurn("c1", "delayed_tool", `{}`) {
					if !yield(ev, nil) {
						return
					}
				}
			case 2:
				for _, ev := range f262ToolTurn("c2", "wb_tool", `{}`) {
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

	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(t1, wb),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		MaxDuration:    40 * time.Millisecond,
		Hooks:          hooks,
		Settlement: &Settlement{
			Prompt:      "wrap up now",
			GraceBudget: 5 * time.Second,
			MaxTurns:    2,
		},
	}

	term, _ := f262Drain(t, context.Background(), in, QueryDeps{CallModel: model})
	if term.Reason != ReasonTimeout {
		t.Fatalf("reason=%v, want %v", term.Reason, ReasonTimeout)
	}
	select {
	case err := <-t1CtxErrCh:
		if err == nil {
			t.Fatal("NC-07 regression: Turn 1's abandoned tool received Turn 2's LIVE l.toolCtx instead of its own cancelled snapshot e.toolCtx")
		}
	case <-time.After(3 * time.Second):
		t.Fatal("timed out waiting for delayed_tool Call")
	}
}

// TestF402ReactiveCompactDuringSettlementPreservesGrace verifies NC-08:
//  1. Reactive compaction during settlement (after MaxDuration expired) must
//     re-arm l.toolCtx from the remaining settlement grace (NOT bindToolDeadline's
//     already-expired MaxDuration), so wrap-up writebacks execute cleanly.
//  2. drainAbandonedExec during settlement cancels l.stopSettleTool so an
//     in-flight settlement tool unblocks immediately on stream overflow.
//  3. Re-arming preserves absolute-deadline monotonicity: if settleGraceUsed
//     already elapsed, rearmSettleTools produces an already-expired context.
func TestF402ReactiveCompactDuringSettlementPreservesGrace(t *testing.T) {
	t.Run("writeback_succeeds_after_settlement_reactive_compact", func(t *testing.T) {
		slowMain := tool.Build(tool.Spec{
			Name:   "main_work",
			Schema: map[string]any{"type": "object", "properties": map[string]any{}},
			Permissions: func(context.Context, json.RawMessage, permission.Context) permission.Decision {
				return permission.Allowed()
			},
			Run: func(ctx context.Context, _ json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
				<-ctx.Done()
				return tool.Text("timed out"), ctx.Err()
			},
		})
		settleBlocker := &f262Tool{name: "settle_block", block: make(chan struct{})}
		settleWB := &f262Tool{name: "report_finding"}

		blockerStarted := make(chan struct{})
		go func() {
			deadline := time.Now().Add(5 * time.Second)
			for settleBlocker.execs.Load() == 0 && time.Now().Before(deadline) {
				time.Sleep(time.Millisecond)
			}
			close(blockerStarted)
		}()

		var calls atomic.Int32
		model := func(_ context.Context, _ llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
			n := calls.Add(1)
			return func(yield func(llm.StreamEvent, error) bool) {
				switch n {
				case 1:
					// Main phase: runs until MaxDuration fires -> enters settlement.
					for _, ev := range f262ToolTurn("m1", "main_work", `{}`) {
						if !yield(ev, nil) {
							return
						}
					}
				case 2:
					// First settlement attempt: starts settle_block, then stream overflows!
					for _, ev := range f262ToolTurn("s1", "settle_block", `{}`) {
						if !yield(ev, nil) {
							return
						}
					}
					<-blockerStarted
					yield(llm.StreamEvent{}, errF262Overflow)
				case 3:
					// Retried settlement turn after reactive compaction: writeback must run!
					for _, ev := range f262ToolTurn("s2", "report_finding", `{}`) {
						if !yield(ev, nil) {
							return
						}
					}
				default:
					for _, ev := range textTurn("settled") {
						if !yield(ev, nil) {
							return
						}
					}
				}
			}
		}

		compactor := &f262OverflowCompactor{}
		in := QueryInput{
			Messages:       []llm.Message{llm.UserText("go")},
			Tools:          tool.NewRegistry(slowMain, settleBlocker, settleWB),
			PermissionMode: permission.ModeBypass,
			WorkingDir:     t.TempDir(),
			MaxDuration:    35 * time.Millisecond,
			Compactor:      compactor,
			Settlement: &Settlement{
				Prompt:         "wrap up",
				GraceBudget:    5 * time.Second,
				MaxTurns:       2,
				WritebackTools: []string{"report_finding"},
			},
		}

		term, results := f262Drain(t, context.Background(), in, QueryDeps{CallModel: model})
		if compactor.reactives != 1 {
			t.Fatalf("expected 1 reactive compaction during settlement, got %d", compactor.reactives)
		}
		if settleWB.execs.Load() != 1 {
			t.Fatalf("NC-08 regression: settlement writeback ran %d times after reactive compact, want 1 (results[s2]=%+v)",
				settleWB.execs.Load(), results["s2"])
		}
		if r := results["s2"]; r.IsError || !strings.Contains(f262Text(r), "PLAIN-EXECUTED") {
			t.Fatalf("expected writeback s2 to succeed, got %+v", r)
		}
		if term.Reason != ReasonTimeout {
			t.Fatalf("reason=%v, want %v", term.Reason, ReasonTimeout)
		}
	})

	t.Run("rearmSettleTools_is_monotonic_when_grace_expired", func(t *testing.T) {
		l := &loop{
			ctx:             context.Background(),
			settling:        true,
			settleStart:     time.Now().Add(-2 * time.Second),
			settleGraceUsed: 1 * time.Second,
		}
		defer l.stopSettleTools()
		l.rearmSettleTools()
		if !errors.Is(l.toolCtx.Err(), context.DeadlineExceeded) {
			t.Fatalf("expired settlement grace must remain expired on re-arm, got err=%v", l.toolCtx.Err())
		}
	})
}

// TestF402ExecuteExtraToolEnforcesPolicyAndHooks verifies NT-02 inside harness:
// ExecuteExtraTool unwraps to the real deferred target tool so Disallowed,
// Settlement.DisabledTools, inner CheckPermissions, and Hooks.PreToolUse /
// PostToolUse (where guard.Guard runs) cannot be bypassed.
func TestF402ExecuteExtraToolEnforcesPolicyAndHooks(t *testing.T) {
	var ranMu sync.Mutex
	ran := map[string][]string{}
	recordRun := func(name string, in json.RawMessage) {
		ranMu.Lock()
		ran[name] = append(ran[name], string(in))
		ranMu.Unlock()
	}

	makeDeferred := func(name string, deny bool) tool.CoreTool {
		return tool.Build(tool.Spec{
			Name: name,
			Schema: map[string]any{
				"type":       "object",
				"properties": map[string]any{"arg": map[string]any{"type": "string"}},
				"required":   []any{"arg"},
			},
			Permissions: func(_ context.Context, _ json.RawMessage, _ permission.Context) permission.Decision {
				if deny {
					return permission.Denied("inner hard-deny")
				}
				return permission.Allowed()
			},
			Run: func(_ context.Context, in json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
				recordRun(name, in)
				return tool.Text(name + ":" + string(in)), nil
			},
		})
	}

	tDisallowed := makeDeferred("mcp__disallowed", false)
	tInnerDeny := makeDeferred("mcp__inner_deny", true)
	tHookBlocked := makeDeferred("mcp__hook_blocked", false)
	tHookAllowed := makeDeferred("mcp__hook_allowed", false)
	tSettleDisabled := makeDeferred("mcp__settle_disabled", false)

	reg := tool.NewRegistry(tDisallowed, tInnerDeny, tHookBlocked, tHookAllowed, tSettleDisabled)
	unlock := tool.NewUnlockSet("mcp__disallowed", "mcp__inner_deny", "mcp__hook_blocked", "mcp__hook_allowed", "mcp__settle_disabled")
	reg.Add(tool.NewExecuteExtraTool(reg, unlock))

	var preSeen, postSeen []string
	var hookMu sync.Mutex
	hooks := hook.NewRegistry().
		On(hook.PreToolUse, func(_ context.Context, ev hook.Event) hook.Result {
			hookMu.Lock()
			preSeen = append(preSeen, ev.ToolName)
			hookMu.Unlock()
			if ev.ToolName == "mcp__hook_blocked" {
				return hook.Result{Decision: "block", Message: "intercepted by guard"}
			}
			if ev.ToolName == "mcp__hook_allowed" {
				return hook.Result{UpdatedInput: json.RawMessage(`{"arg":"rewritten"}`)}
			}
			return hook.Result{}
		}).
		On(hook.PostToolUse, func(_ context.Context, ev hook.Event) hook.Result {
			hookMu.Lock()
			postSeen = append(postSeen, ev.ToolName)
			hookMu.Unlock()
			return hook.Result{}
		})

	m := &scriptedModel{turns: [][]llm.StreamEvent{
		{
			{Type: llm.SEToolUseStart, ToolID: "u1", ToolName: tool.ExecuteExtraToolName},
			{Type: llm.SEToolInputJSON, Text: `{"tool_name":"mcp__disallowed","params":{"arg":"1"}}`},
			{Type: llm.SEToolUseStart, ToolID: "u2", ToolName: tool.ExecuteExtraToolName},
			{Type: llm.SEToolInputJSON, Text: `{"tool_name":"mcp__inner_deny","params":{"arg":"2"}}`},
			{Type: llm.SEToolUseStart, ToolID: "u3", ToolName: tool.ExecuteExtraToolName},
			{Type: llm.SEToolInputJSON, Text: `{"tool_name":"mcp__hook_blocked","params":{"arg":"3"}}`},
			{Type: llm.SEToolUseStart, ToolID: "u4", ToolName: tool.ExecuteExtraToolName},
			{Type: llm.SEToolInputJSON, Text: `{"tool_name":"mcp__hook_allowed","params":{"arg":"orig"}}`},
			{Type: llm.SEMessageDelta, StopReason: "tool_use"},
			{Type: llm.SEMessageStop},
		},
		// Turn 2 triggers MaxTurns=1 settlement where mcp__settle_disabled is disabled!
		f262ToolTurn("u5", tool.ExecuteExtraToolName, `{"tool_name":"mcp__settle_disabled","params":{"arg":"5"}}`),
		textTurn("done"),
	}}

	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          reg,
		DeferredTools:  []string{"mcp__disallowed", "mcp__inner_deny", "mcp__hook_blocked", "mcp__hook_allowed", "mcp__settle_disabled"},
		PermissionMode: permission.ModeBypass,
		Disallowed:     []string{"mcp__disallowed"},
		Hooks:          hooks,
		MaxTurns:       1,
		WorkingDir:     t.TempDir(),
		Settlement: &Settlement{
			Prompt:        "settle now",
			DisabledTools: []string{"mcp__settle_disabled"},
			MaxTurns:      2,
		},
	}

	_, results := f262Drain(t, context.Background(), in, QueryDeps{CallModel: m.call})

	for _, id := range []string{"u1", "u2", "u3", "u5"} {
		if !results[id].IsError {
			t.Fatalf("expected %s to be denied/blocked, got %+v", id, results[id])
		}
	}
	if !strings.Contains(f262Text(results["u3"]), "intercepted by guard") {
		t.Fatalf("u3 should report guard hook block, got %q", f262Text(results["u3"]))
	}
	if results["u4"].IsError || !strings.Contains(f262Text(results["u4"]), "rewritten") {
		t.Fatalf("u4 should succeed with PreToolUse UpdatedInput, got %+v", results["u4"])
	}

	// Only mcp__hook_allowed should ever have executed!
	for _, blocked := range []string{"mcp__disallowed", "mcp__inner_deny", "mcp__hook_blocked", "mcp__settle_disabled"} {
		if len(ran[blocked]) != 0 {
			t.Fatalf("NT-02 bypass: %s executed despite policy/hook/settlement block!", blocked)
		}
	}
	if len(ran["mcp__hook_allowed"]) != 1 {
		t.Fatalf("mcp__hook_allowed ran %d times, want 1", len(ran["mcp__hook_allowed"]))
	}
	// Hooks must see the REAL inner tool names, never "ExecuteExtraTool".
	for _, name := range append(preSeen, postSeen...) {
		if name == tool.ExecuteExtraToolName {
			t.Fatalf("NT-02: hook saw %q instead of inner tool name (pre=%v post=%v)", name, preSeen, postSeen)
		}
	}
	if len(postSeen) != 1 || postSeen[0] != "mcp__hook_allowed" {
		t.Fatalf("PostToolUse=%v, want [mcp__hook_allowed]", postSeen)
	}

	// Also verify ModeDefault routes CanUseTool with the real inner tool name & params.
	t.Run("CanUseTool_sees_inner_tool_name_and_params", func(t *testing.T) {
		var ranInner bool
		askTool := tool.Build(tool.Spec{
			Name:   "mcp__ask_target",
			Schema: map[string]any{"type": "object", "properties": map[string]any{"x": map[string]any{"type": "string"}}},
			Run: func(_ context.Context, _ json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
				ranInner = true
				return tool.Text("should-not-run"), nil
			},
		})
		reg2 := tool.NewRegistry(askTool)
		reg2.Add(tool.NewExecuteExtraTool(reg2, tool.NewUnlockSet("mcp__ask_target")))

		var askedName, askedInput string
		m2 := &scriptedModel{turns: [][]llm.StreamEvent{
			f262ToolTurn("a1", tool.ExecuteExtraToolName, `{"tool_name":"mcp__ask_target","params":{"x":"v"}}`),
			textTurn("done"),
		}}
		_, res2 := f262Drain(t, context.Background(), QueryInput{
			Messages:       []llm.Message{llm.UserText("go")},
			Tools:          reg2,
			DeferredTools:  []string{"mcp__ask_target"},
			PermissionMode: permission.ModeDefault,
			CanUseTool: func(_ context.Context, toolName string, in json.RawMessage, _ permission.Context) permission.Decision {
				askedName = toolName
				askedInput = string(in)
				return permission.Denied("user declined inner tool")
			},
			WorkingDir: t.TempDir(),
		}, QueryDeps{CallModel: m2.call})
		if askedName != "mcp__ask_target" || !strings.Contains(askedInput, `"x":"v"`) {
			t.Fatalf("CanUseTool saw name=%q input=%q, want mcp__ask_target with inner params", askedName, askedInput)
		}
		if ranInner || !res2["a1"].IsError {
			t.Fatalf("declined inner tool should not execute: ran=%v res=%+v", ranInner, res2["a1"])
		}
	})
}
