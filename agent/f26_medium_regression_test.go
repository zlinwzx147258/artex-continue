package agent

// F26 regression guards (agent package). Each test names the OCR finding it pins.

import (
	"context"
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

// namePanicTool is an actool.CoreTool whose Name() itself panics, so any code path
// that names a tool while recovering panics again.
type namePanicTool struct{}

func (n *namePanicTool) Name() string                           { panic("Name() exploded") }
func (n *namePanicTool) Description() string                    { return "" }
func (n *namePanicTool) Prompt() string                         { return "" }
func (n *namePanicTool) InputSchema() map[string]any            { return nil }
func (n *namePanicTool) IsReadOnly(json.RawMessage) bool        { return false }
func (n *namePanicTool) IsConcurrencySafe(json.RawMessage) bool { return false }

func (n *namePanicTool) CheckPermissions(context.Context, json.RawMessage, permission.Context) permission.Decision {
	return permission.Allowed()
}

func (n *namePanicTool) Call(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
	panic("Call() exploded")
}

// TestGuardPanicSurvivesNamePanic pins OCR 1: the recover path called g.Name()
// unconditionally, so a tool that panics inside Name() (typed-nil / half-built)
// re-panicked from the deferred recover and escaped the process's last defence.
func TestGuardPanicSurvivesNamePanic(t *testing.T) {
	// A typed-nil CoreTool: non-nil interface, nil dynamic value.
	var typedNil *namePanicTool
	guarded := guardPanic(typedNil)
	if guarded == nil {
		t.Fatal("guardPanic returned an unguarded nil for a typed-nil tool")
	}
	res, err := guarded.Call(context.Background(), json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatalf("expected a tool error result rather than a returned error, got %v", err)
	}
	if !res.IsError {
		t.Fatalf("typed-nil tool call should be an error result, got %q", res.Flatten())
	}
}

// TestGuardPanicNilToolIsHandled covers the plain nil interface too.
//
// Updated by F84: returning nil dropped the entry from the tool list, so the model
// silently never saw that tool (indistinguishable from a permission decision).
// A plain nil now becomes a named stub whose calls fail loudly; see
// TestF84PlainNilToolStaysVisible for the full contract.
func TestGuardPanicNilToolIsHandled(t *testing.T) {
	g := guardPanic(nil)
	if g == nil {
		t.Fatal("plain nil tool must not be dropped from the tool list")
	}
	if g.Name() == "" {
		t.Fatal("stub for a nil tool must still have a name")
	}
	res, err := g.Call(context.Background(), json.RawMessage(`{}`), nil)
	if err != nil || !res.IsError {
		t.Fatalf("nil tool stub should return a tool error, got IsError=%v err=%v", res.IsError, err)
	}
}

// TestAbortReasonNeverPanicsOnTypedNil pins OCR 2: a typed-nil *AbortCause stored
// via context.WithCancelCause made errors.As succeed with ac == nil, and the very
// next field access (ac.Code) panicked. Error() must also survive a nil receiver.
func TestAbortReasonNeverPanicsOnTypedNil(t *testing.T) {
	var cause *AbortCause
	if got := cause.Error(); got == "" {
		t.Error("nil AbortCause.Error() should describe the missing cause, got empty")
	}

	cctx, cancel := context.WithCancelCause(context.Background())
	cancel(cause) // the interface now holds (*AbortCause)(nil)
	code, short, text, ok := AbortReason(cctx)
	if !ok {
		t.Fatal("a typed-nil cause should still be attributed, not dropped")
	}
	if code == "" || short == "" || text == "" {
		t.Errorf("attribution returned empty fields: code=%q short=%q text=%q", code, short, text)
	}
	if code == "canceled_no_cause" {
		t.Errorf("typed-nil cause was mis-attributed as %q", code)
	}
}

// TestClampMaxDurationUsesRealRemaining pins OCR 14: the 1s floor was applied
// before the attribution test, so an already-expired task with a sub-second own
// budget was judged "not clamped" and still ran its own budget past the deadline.
func TestClampMaxDurationUsesRealRemaining(t *testing.T) {
	expired := time.Now().Add(-30 * time.Second).Unix()

	// Task already past its deadline, own budget 500ms: the TASK deadline binds.
	eff, clamped := clampMaxDuration(expired, 500*time.Millisecond)
	if !clamped {
		t.Error("expired deadline with a sub-second own budget must be reported as clamped")
	}
	if eff < time.Second {
		t.Errorf("eff = %v; harness reads <=0 as unlimited, so it must stay floored at 1s", eff)
	}

	// ~500ms remaining, own budget 900ms: the task binds, and eff must not exceed
	// the real remaining time (the old code returned 900ms and overran the deadline).
	soon := time.Now().Add(900 * time.Millisecond).Unix()
	eff, clamped = clampMaxDuration(soon, 1500*time.Millisecond)
	if !clamped {
		t.Error("900ms remaining vs 1500ms own budget must be reported as clamped")
	}
	if eff > 1100*time.Millisecond {
		t.Errorf("eff = %v exceeded the real remaining time; the 1s floor must only apply to the result", eff)
	}

	// No deadline: unchanged pass-through.
	if eff, clamped = clampMaxDuration(0, 7*time.Second); eff != 7*time.Second || clamped {
		t.Errorf("no deadline: got (%v, %v), want (7s, false)", eff, clamped)
	}

	// Plenty of time and a small own budget: the run's own budget binds, not the task.
	if _, clamped = clampMaxDuration(time.Now().Add(time.Hour).Unix(), time.Second); clamped {
		t.Error("a 1s own budget inside a 1h deadline must not be reported as task-clamped")
	}
}

// TestTerminalReasonLabelDistinguishesMissingEvent pins OCR 16: an empty reason
// was always labelled context_canceled, even when the context was never cancelled.
func TestTerminalReasonLabelDistinguishesMissingEvent(t *testing.T) {
	live := context.Background()
	if got := terminalReasonLabel("", live); got != "no_terminal_event" {
		t.Errorf("label for an empty reason with a live context = %q, want no_terminal_event", got)
	}
	if hint := terminalReasonHint("", live); strings.Contains(hint, "已取消") {
		t.Errorf("hint for a live context must not claim cancellation: %q", hint)
	}

	cancelled, cancel := context.WithCancel(context.Background())
	cancel()
	if got := terminalReasonLabel("", cancelled); got != "context_canceled" {
		t.Errorf("cancelled context label = %q, want context_canceled", got)
	}
	if hint := terminalReasonHint("", cancelled); !strings.Contains(hint, "已取消") {
		t.Errorf("cancelled context hint = %q, want it to mention cancellation", hint)
	}
}

// TestConversationIDFromSessionRejectsMalformed pins OCR 13: a "conv-" session id
// whose suffix is not a positive number silently became ConversationID 0, which
// then turned side-question capture off with no trace.
func TestConversationIDFromSessionRejectsMalformed(t *testing.T) {
	for _, bad := range []string{"conv-", "conv-abc", "conv-1x", "conv-99999999999999999999", "conv-0", "conv--3"} {
		if id, ok := conversationIDFromSession(bad); ok {
			t.Errorf("session %q parsed as conversation id %d, want rejection", bad, id)
		}
	}
	if id, ok := conversationIDFromSession("conv-42"); !ok || id != 42 {
		t.Errorf("conv-42 = (%d, %v), want (42, true)", id, ok)
	}
	if _, ok := conversationIDFromSession("exp1-worker"); ok {
		t.Error("a non-conv session must not report a conversation id")
	}
	if _, ok := conversationIDFromSession(""); ok {
		t.Error("an empty session must not report a conversation id")
	}
}
