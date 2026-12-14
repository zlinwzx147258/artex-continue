package harness

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"runtime/debug"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

// deferredResolver is optionally implemented by tool.ExecuteExtraTool so the
// harness can unwrap a deferred call to its real target tool and enforce the
// full Disallowed, Settlement.DisabledTools, CheckPermissions, and
// Hooks.PreToolUse/PostToolUse pipeline against the inner tool (NT-02).
type deferredResolver interface {
	ResolveDeferred(in json.RawMessage) (inner tool.CoreTool, name string, params json.RawMessage, errMsg string)
}

// rawInputTool is the optional opt-out from schema validation. Discovered by
// assertion rather than declared on tool.CoreTool, so hosts implementing that
// interface are unaffected.
type rawInputTool interface{ AcceptsRawInput() bool }

func acceptsRawInput(t tool.CoreTool) bool {
	r, ok := t.(rawInputTool)
	return ok && r.AcceptsRawInput()
}

// execOne resolves, permission-checks, and runs a single tool call, returning a
// tool_result block and any extra messages the tool injects after its result
// (Result.Extra — e.g. the Skill tool's instructions message). It never panics;
// failures become error results. It is safe to call from the streaming
// executor's goroutines (read-only access to loop config; permission/hook
// callbacks are the host's responsibility to make safe).
//
// R101: "never panics" is enforced here rather than assumed. This runs on the
// streaming executor's OWN goroutine (streamExec.processQueue → `go e.run(t)`),
// so a panic raised by any host callback reached below — schema, permission
// judge, IsReadOnly/CheckPermissions, a Pre/PostToolUse hook, or the tool body
// itself — has no recover above it on that stack: it takes the whole PROCESS
// down, killing every other concurrent run. Hosts do wrap CoreTool.Call
// (server-side guardPanic), but that guard cannot see the other callbacks, and
// nothing guarded the execution goroutine itself.
//
// The panic is reported with its FULL stack (debug.Stack preserves the frames
// from the panic site, not just this recovery point) so the logic bug stays
// diagnosable — turning it into a silent error result would trade a crash for a
// mystery. The result is an ordinary tool error, so the model sees a failed call
// and can change approach instead of the run dying.
func (l *loop) execOne(toolCtx context.Context, disabledTools []string, use llm.ContentBlock, emitProgress func(tool.ProgressInfo)) (res llm.ContentBlock, extra []llm.Message) {
	// The recovery must not call back into the tool it is protecting (a
	// half-built host tool can panic in Name() too, and a panic inside this
	// deferred func escapes the last line of defence). Only the plain fields of
	// the already-copied `use` block are used to describe the failure.
	defer func() {
		if r := recover(); r != nil {
			name := use.Name
			if name == "" {
				name = "unknown"
			}
			log.Printf("[harness] tool %s panic: %v\n%s", name, r, debug.Stack())
			res = llm.ToolResultText(use.ID, fmt.Sprintf(
				"Error: 工具 %s 内部错误：%v（本次调用已失败；请勿原样重试同一调用，换参数或改用别的工具）", name, r), true)
			extra = nil
		}
	}()
	return l.execOneUnsafe(toolCtx, disabledTools, use, emitProgress)
}

// execOneUnsafe is execOne's body. It is deliberately unexported-and-unsuffixed
// for callers: execOne is the only entry point, so the panic barrier above can
// never be bypassed by a future call site.
func (l *loop) execOneUnsafe(toolCtx context.Context, disabledTools []string, use llm.ContentBlock, emitProgress func(tool.ProgressInfo)) (llm.ContentBlock, []llm.Message) {
	t, ok := l.in.Tools.Get(use.Name)
	if !ok {
		return llm.ToolResultText(use.ID, fmt.Sprintf("Error: unknown tool %q", use.Name), true), nil
	}
	input := use.Input

	// Schema validation (FR-04.5).
	//
	// A tool may opt out by reporting AcceptsRawInput: it parses its own
	// arguments and would rather repair a malformed call than have it rejected
	// here, where the only possible answer is a generic error. The schema is
	// still advertised to the model either way — see tool.Spec.RawInput.
	if !acceptsRawInput(t) {
		if err := tool.ValidateInput(t.InputSchema(), input); err != nil {
			return llm.ToolResultText(use.ID, "Error: invalid tool input: "+err.Error(), true), nil
		}
	}

	mode := l.in.PermissionMode
	if l.in.PermissionModeFunc != nil {
		mode = l.in.PermissionModeFunc()
	}
	disallowed := l.in.Disallowed
	if len(disabledTools) > 0 {
		merged := make([]string, 0, len(l.in.Disallowed)+len(disabledTools))
		merged = append(merged, l.in.Disallowed...)
		merged = append(merged, disabledTools...)
		disallowed = merged
	}
	pc := permission.Context{
		Mode:       mode,
		WorkingDir: l.in.WorkingDir,
		Allowed:    l.in.Allowed,
		Disallowed: disallowed,
	}

	// NT-02: if this call invokes ExecuteExtraTool, check whether ExecuteExtraTool
	// itself is disallowed, then unwrap to the inner deferred tool so Disallowed,
	// Settlement.DisabledTools, inner CheckPermissions, permission modes, and
	// Hooks.PreToolUse/PostToolUse (where guard.Guard runs) all evaluate the real
	// target tool and its inner params.
	evalName := use.Name
	if dr, ok := t.(deferredResolver); ok {
		if outer := permission.Evaluate(l.ctx, permission.Request{
			ToolName:     use.Name,
			Input:        input,
			IsReadOnly:   false,
			ToolDecision: permission.Allowed(),
			Ctx:          permission.Context{Mode: permission.ModeBypass, Disallowed: disallowed},
		}); outer.Behavior != permission.Allow {
			msg := outer.Message
			if msg == "" {
				msg = "denied"
			}
			return llm.ToolResultText(use.ID, "Tool call was not permitted: "+msg, true), nil
		}
		inner, innerName, innerParams, errMsg := dr.ResolveDeferred(input)
		if errMsg != "" {
			return llm.ToolResultText(use.ID, errMsg, true), nil
		}
		t = inner
		evalName = innerName
		input = innerParams
	}

	dec := permission.Evaluate(l.ctx, permission.Request{
		ToolName:     evalName,
		Input:        input,
		IsReadOnly:   t.IsReadOnly(input),
		ToolDecision: t.CheckPermissions(l.ctx, input, pc),
		Ctx:          pc,
		Ask:          l.in.CanUseTool,
	})
	if dec.Behavior != permission.Allow {
		msg := dec.Message
		if msg == "" {
			msg = "denied"
		}
		return llm.ToolResultText(use.ID, "Tool call was not permitted: "+msg, true), nil
	}
	if len(dec.UpdatedInput) > 0 {
		input = dec.UpdatedInput
	}

	// Pre-tool hook.
	if l.in.Hooks != nil {
		if block, msg, updated := l.in.Hooks.PreToolUse(l.ctx, evalName, input); block {
			return llm.ToolResultText(use.ID, "Blocked by hook: "+msg, true), nil
		} else if len(updated) > 0 {
			input = updated
		}
	}

	tc := &tool.ToolContext{
		WorkingDir:     l.in.WorkingDir,
		AgentID:        l.in.AgentID,
		ToolUseID:      use.ID,
		Emit:           emitProgress,
		OutputDir:      l.in.ToolOutputDir,
		MaxOutputChars: l.in.MaxToolOutputChars,
		Tasks:          l.in.Tasks,
		Env:            l.in.BashEnv,
	}
	if toolCtx == nil {
		toolCtx = l.ctx
	}
	// toolCtx is the snapshotted context for this executor (NC-07): carries the
	// run's MaxDuration deadline during the main phase, or the wrap-up grace
	// during settlement. Reading the snapshotted parameter instead of mutable
	// l.toolCtx avoids both the data race and stale-context leaks on abandoned
	// tool goroutines.
	res, err := t.Call(toolCtx, input, tc)
	if err != nil {
		res = tool.Errorf("Error: " + err.Error())
	}
	// Global output cap at the single post-tool choke point: EVERY tool —
	// built-in, MCP, custom, host — is bounded here regardless of whether it
	// remembered to Capture itself, so no tool can overflow the context window
	// (the failure mode that motivated this net). CaptureOnce is idempotent:
	// output a tool already spilled/truncated carries a marker and is left
	// untouched, so this never double-truncates or double-spills.
	res = capOutput(tc, res)

	if l.in.Hooks != nil {
		// FlattenForHook, not Flatten: the hook's result argument is persisted
		// (logs, activity records, audit trails), and Flatten would hand it an
		// image block's multi-megabyte base64. Non-text blocks become a short
		// placeholder there; text-only results are unchanged byte for byte.
		raw, _ := json.Marshal(res.FlattenForHook())
		l.in.Hooks.PostToolUse(l.ctx, evalName, input, raw, res.IsError)
	}

	content := res.Content
	if len(content) == 0 {
		content = []llm.ContentBlock{llm.TextBlock("(no output)")}
	}
	return llm.ContentBlock{Type: llm.BlockToolResult, ToolUseID: use.ID, Content: content, IsError: res.IsError}, res.Extra
}

// capOutput runs every text block of a tool result through the idempotent
// output cap (tool.CaptureOnce). Non-text blocks pass through untouched. It is
// the one place that guarantees no tool's output — however constructed — can
// blow past the context budget.
//
// The re-marshal guard is what makes "untouched" a checked invariant rather than
// an assumption: this loop is the single choke point every tool's result passes
// through, so if a refactor ever routed the WRONG field into CaptureOnce — the
// natural mistake being to cap the whole result, or to iterate a block's nested
// content — an image's Data would be clipped mid-base64 and every provider would
// answer with an opaque 400. Encoding only the non-text blocks and comparing
// bytes catches that immediately and in place.
//
// Cost is one encode of the image blocks per tool call whose result carries one
// (text-only results, i.e. almost all of them, skip it entirely). That is far
// cheaper than the alternative: an image that reaches the wire corrupted is
// undiagnosable from the provider's error.
func capOutput(tc *tool.ToolContext, res tool.Result) tool.Result {
	before, hadNonText := nonTextFingerprint(res.Content)
	for i, b := range res.Content {
		if b.Type == llm.BlockText {
			res.Content[i].Text = tool.CaptureOnce(tc, b.Text)
		}
	}
	if !hadNonText {
		return res
	}
	// ok is false only if a non-text block cannot be encoded; the loop above cannot
	// cause that (it writes BlockText.Text alone), so treat it as "cannot verify"
	// and pass the result through rather than replacing a healthy one.
	after, ok := nonTextFingerprint(res.Content)
	if !ok {
		return res
	}
	if after != before {
		// Unreachable while the loop above only touches BlockText. Fail loudly
		// rather than ship a corrupt image: the result must still be a valid
		// request, so the blocks are replaced by a placeholder the model can read.
		res.Content = []llm.ContentBlock{llm.TextBlock(
			"[non-text tool output was dropped: it could not be passed through the output cap intact]")}
		res.IsError = true
		return res
	}
	return res
}

// nonTextFingerprint encodes the result's non-text blocks so a caller can prove
// they survived an operation byte for byte. It reports false when there are none,
// letting callers skip the comparison (and its allocation) entirely.
func nonTextFingerprint(blocks []llm.ContentBlock) (string, bool) {
	var nt []llm.ContentBlock
	for _, b := range blocks {
		if b.Type != llm.BlockText {
			nt = append(nt, b)
		}
	}
	if len(nt) == 0 {
		return "", false
	}
	enc, err := json.Marshal(nt)
	if err != nil {
		return "", false
	}
	return string(enc), true
}
