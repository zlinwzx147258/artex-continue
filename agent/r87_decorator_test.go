package agent

// R87 · 装饰器丢失可选能力（raw-input 逃生门）的红/绿实证。
//
// 背景：harness.execOne 用【可选接口断言】发现「本工具自己解析参数、跳过 schema 校验」：
//
//	type rawInputTool interface{ AcceptsRawInput() bool }
//
// noa 的 Compress 工具正是靠它把 provider 弄坏的参数（截断/围栏/尾逗号）交给
// noa.ParseCompressArgs 抢修（见 noaadapter/tool_compress.go 与 toolgate_test.go）。
// 该 opt-out 一旦在装配链上丢失，抢修代码就永久不可达，模型只会收到一句
// "invalid tool input" —— 而这正是那个测试存在的理由。
//
// agent 层的两个装饰器（DecorateTool / guardPanic）都通过【内嵌 CoreTool 接口】
// 转发行为。Go 只提升内嵌接口声明的方法，而 CoreTool 没有 AcceptsRawInput，
// 于是这两个包装器把它吞掉了。

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

// r87RawTool is a stand-in for a self-parsing tool: it opts out of the schema
// gate exactly the way noa's Compress does.
type r87RawTool struct{ actool.CoreTool }

func (r87RawTool) AcceptsRawInput() bool { return true }

func r87RawToolFixture() actool.CoreTool {
	return r87RawTool{CoreTool: actool.Build(actool.Spec{
		Name:   "Probe",
		Schema: map[string]any{"type": "object", "properties": map[string]any{"content": map[string]any{"type": "string"}}, "required": []any{"content"}},
		Run: func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
			return actool.Text("ok"), nil
		},
	})}
}

func r87AcceptsRaw(t actool.CoreTool) bool {
	if r, ok := t.(interface{ AcceptsRawInput() bool }); ok {
		return r.AcceptsRawInput()
	}
	return false
}

// The fixture must itself be recognised, or the test below proves nothing.
func TestR87RawInputFixtureIsRecognised(t *testing.T) {
	if !r87AcceptsRaw(r87RawToolFixture()) {
		t.Fatal("fixture does not satisfy the harness assertion it stands for")
	}
}

// DecorateTool (used by ToolResolve for EVERY tool that has a DB row, and by
// findingWorkflowTools) must forward the opt-out. RED before the fix: the
// decorated tool reports false, so a truncated call is rejected by the harness
// before the tool's own repair parser can see it.
func TestR87DecorateToolPreservesRawInputOptOut(t *testing.T) {
	_ = permission.Allow
	_ = llm.RoleUser
	decorated := DecorateTool(r87RawToolFixture(), "overridden description", nil)
	if !r87AcceptsRaw(decorated) {
		t.Fatal("DecorateTool dropped AcceptsRawInput: the harness re-enables schema validation " +
			"for a tool that opted out, making its own argument repair unreachable in production")
	}
}

// guardPanic wraps every tool the agent can reach (applied last in AugmentTools).
func TestR87GuardPanicPreservesRawInputOptOut(t *testing.T) {
	if !r87AcceptsRaw(guardPanic(r87RawToolFixture())) {
		t.Fatal("guardPanic dropped AcceptsRawInput: a guarded self-parsing tool loses its opt-out")
	}
}

// The decorator must keep forwarding everything it already forwarded.
func TestR87DecorateToolStillForwardsCoreBehaviour(t *testing.T) {
	inner := r87RawToolFixture()
	decorated := DecorateTool(inner, "desc override", nil)
	if decorated.Name() != inner.Name() {
		t.Fatalf("Name=%q want %q", decorated.Name(), inner.Name())
	}
	if decorated.Description() != "desc override" {
		t.Fatalf("Description=%q; override lost", decorated.Description())
	}
	if _, err := decorated.Call(context.Background(), json.RawMessage(`{}`), nil); err != nil {
		t.Fatalf("Call: %v", err)
	}
	if r87AcceptsRaw(guardPanic(missingToolStub{})) {
		t.Fatal("missingToolStub must not claim to accept raw input")
	}
}

// NEGATIVE CONTROL — the forwarder must not turn the opt-out ON for tools that
// never asked for it. If it did, wrapping would silently disable schema
// validation for every built-in tool, which is a security-relevant change (the
// same property noaadapter/TestDefaultToolsDoNotOptOutOfValidation guards).
func TestR87WrappersDoNotGrantRawInputToOrdinaryTools(t *testing.T) {
	plain := actool.Build(actool.Spec{
		Name:   "Plain",
		Schema: map[string]any{"type": "object", "properties": map[string]any{"content": map[string]any{"type": "string"}}},
		Run:    func(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) { return actool.Text("ok"), nil },
	})
	if r87AcceptsRaw(plain) {
		t.Fatal("fixture opts out; the test cannot distinguish anything")
	}
	if r87AcceptsRaw(DecorateTool(plain, "d", nil)) {
		t.Fatal("DecorateTool granted raw-input to a tool that never opted out — its arguments " +
			"are no longer schema-checked before it runs")
	}
	if r87AcceptsRaw(guardPanic(plain)) {
		t.Fatal("guardPanic granted raw-input to a tool that never opted out")
	}
}
