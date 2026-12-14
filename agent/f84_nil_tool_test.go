package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

// TestF84PlainNilToolStaysVisible pins the R49-confirmed defect: guardPanic returned
// plain nil unchanged, so the entry vanished from the tool list. A typed-nil *is*
// covered (the interface is non-nil and gets wrapped), so the old comment claiming
// "typed-nil included" described a behaviour the nil branch never had.
//
// A missing tool is indistinguishable from "this agent isn't allowed to use it" at
// the model's end, so the failure must surface as a tool error instead.
func TestF84PlainNilToolStaysVisible(t *testing.T) {
	guarded := guardPanic(nil)
	if guarded == nil {
		t.Fatal("plain nil tool was dropped from the list; it must become a named stub")
	}
	if name := guarded.Name(); name == "" {
		t.Fatal("nil tool stub has no name — the model cannot reference it")
	}
	if desc := guarded.Description(); desc == "" {
		t.Fatal("nil tool stub has no description")
	}
	if _, ok := guarded.InputSchema()["type"]; !ok {
		t.Fatalf("nil tool stub must advertise an object schema, got %#v", guarded.InputSchema())
	}

	// Calling it must fail as a tool error (not panic, not a silent success).
	res, err := guarded.Call(context.Background(), json.RawMessage(`{}`), nil)
	if err != nil {
		t.Fatalf("nil tool call returned a transport error: %v", err)
	}
	if !res.IsError || !strings.Contains(res.Flatten(), "nil") {
		t.Fatalf("nil tool call should explain itself, got IsError=%v %q", res.IsError, res.Flatten())
	}

	// And it must not be authorisable: a stub has nothing to run.
	if dec := guarded.CheckPermissions(context.Background(), json.RawMessage(`{}`), permission.Context{}); dec.Behavior != permission.Deny {
		t.Fatalf("nil tool stub auto-allowed: %+v", dec)
	}

	// A real tool is still wrapped and still executes exactly once.
	called := 0
	real := actool.Build(actool.Spec{Name: "real", Run: func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
		called++
		return actool.Result{}, nil
	}})
	if out := guardPanic(real); out.Name() != "real" {
		t.Fatalf("guardPanic changed a real tool's name: %q", out.Name())
	}
	if _, err := guardPanic(real).Call(context.Background(), json.RawMessage(`{}`), nil); err != nil || called != 1 {
		t.Fatalf("wrapped real tool did not run (called=%d err=%v)", called, err)
	}
}

// TestF84TypedNilStillGuarded guards against the fix regressing the typed-nil case:
// it must keep taking the wrapping path (included, not stubbed).
func TestF84TypedNilStillGuarded(t *testing.T) {
	var typedNil *nilTestTool
	g := guardPanic(typedNil)
	if g == nil {
		t.Fatal("typed-nil tool was dropped")
	}
	if _, ok := g.(*guardedTool); !ok {
		t.Fatalf("typed-nil should still be wrapped by guardedTool, got %T", g)
	}
	res, err := g.Call(context.Background(), json.RawMessage(`{}`), nil)
	if err != nil || !res.IsError {
		t.Fatalf("typed-nil call should be an error result, got IsError=%v err=%v", res.IsError, err)
	}
}

type nilTestTool struct{ actool.CoreTool }
