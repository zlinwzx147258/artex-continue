package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"log"
	"runtime/debug"

	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
)

// DeferredInfo carries the deferred-tools wiring an agent needs to build its
// Options: the MCP tool names whose schemas are withheld, the subset listed in the
// global system-prompt block (non-skill-gated), and the shared session unlock set.
// UnlockSkill unlocks a named skill's MCPs — hosts call it to rebuild the unlock set
// from history on a resumed session (design doc C2).
type DeferredInfo struct {
	FindingGuidance string            // derived from the final permitted tools, including DB overrides
	Deferred        []string          // all MCP tool names (schema withheld)
	GlobalNames     []string          // MCP names to list in the system-prompt block
	Unlock          *actool.UnlockSet // shared call-gate; nil when no MCP tools
	UnlockSkill     func(skillName string)
}

// ToolAugment, if set, returns the EXTRA tools an agent should see beyond its
// built-in base set — the agent's visible skills (packed into one Skill meta-tool)
// and visible MCP servers (expanded to mcp__server__tool). It also returns the
// DeferredInfo describing how those MCP tools are deferred/gated. The server wires
// it to the PG agent_visibility table. cleanup releases any spawned MCP clients.
//
// When nil, agents run with only their built-in tools — behavior is unchanged
// until a user assigns a skill/MCP to the agent in the UI.
var ToolAugment func(ctx context.Context, agentKey string) (extra []actool.CoreTool, def DeferredInfo, cleanup func())

// AugmentTools returns base plus the agent's visible skill/MCP tools, the
// DeferredInfo, and a cleanup func the caller must defer (closes MCP clients).
// Built-in base tools are kept as-is — never filtered (内置工具留代码层，不做可见性过滤).
func AugmentTools(ctx context.Context, agentKey string, base []actool.CoreTool) ([]actool.CoreTool, DeferredInfo, func()) {
	var (
		def     DeferredInfo
		cleanup = func() {}
		out     = base
	)
	if ToolAugment != nil {
		var extra []actool.CoreTool
		var cl func()
		extra, def, cl = ToolAugment(ctx, agentKey)
		if cl != nil {
			cleanup = cl
		}
		if len(extra) > 0 {
			out = append(append([]actool.CoreTool{}, base...), extra...)
		}
	}
	// DB tools table has the final say on the built-in tools: drop the ones this
	// agent isn't bound to (or that are disabled) and swap in overridden
	// descriptions/schemas + default injection. MCP/skill/host tools have no row
	// and pass through untouched, so deferred/unlock wiring stays consistent.
	if ToolResolve != nil {
		out = ToolResolve(ctx, agentKey, out)
	}
	out, def.FindingGuidance = findingWorkflowTools(agentKey, out)
	for i, t := range out {
		out[i] = guardPanic(t)
	}
	return out, def, cleanup
}

// guardPanic turns a panicking tool handler into an ordinary tool error. The
// harness runs each tool on its own goroutine, so a panic inside a handler can't
// be recovered by the caller that started the run — it takes the whole process
// down, and on restart the agent replays the same call and crashes again. Applied
// last, so it covers every tool the agent can reach: domain, SDK, MCP and skill.
//
// Two different kinds of "no tool" arrive here and they are NOT the same:
//   - a typed nil (`var t *myTool; guardPanic(t)`): the interface is non-nil, so
//     it is wrapped and every call returns a tool error — included, guarded;
//   - a plain nil interface: there is nothing to wrap, and returning nil drops the
//     entry from the tool list entirely. The model then simply never sees that
//     tool, with no error and no explanation.
//
// Plain nil is therefore replaced by a named stub instead of being dropped. No
// current caller can produce one (every base list comes from actool.Build), but
// "silently missing from the catalog" is indistinguishable from a permission
// decision at the model's end, so the failure has to be visible as a tool error.
func guardPanic(t actool.CoreTool) actool.CoreTool {
	if t == nil {
		return missingToolStub{}
	}
	return &guardedTool{CoreTool: t}
}

// missingToolName is the placeholder name of the stub that replaces a plain nil
// entry. It is deliberately obvious in a transcript: the model is told the tool
// was not initialised rather than being handed a call that silently does nothing.
const missingToolName = "tool_unavailable"

// missingToolStub stands in for a nil tool so the entry stays in the catalog and
// any call to it fails loudly. It never panics and never executes anything.
type missingToolStub struct{}

func (missingToolStub) Name() string { return missingToolName }
func (missingToolStub) Description() string {
	return "占位工具：该工具未能初始化（nil），调用会返回错误而不是静默失败。"
}
func (missingToolStub) Prompt() string                         { return "" }
func (missingToolStub) InputSchema() map[string]any            { return map[string]any{"type": "object"} }
func (missingToolStub) IsReadOnly(json.RawMessage) bool        { return false }
func (missingToolStub) IsConcurrencySafe(json.RawMessage) bool { return false }

func (missingToolStub) CheckPermissions(context.Context, json.RawMessage, permission.Context) permission.Decision {
	return permission.Denied("工具未初始化（nil），无法授权执行")
}

func (missingToolStub) Call(context.Context, json.RawMessage, *actool.ToolContext) (actool.Result, error) {
	return actool.Errorf("工具未正确初始化（nil 工具），本次调用已跳过"), nil
}

// guardedTool embeds CoreTool so every other method is promoted unchanged; Call
// is the only one that needs the panic barrier.
type guardedTool struct{ actool.CoreTool }

// safeName reports the wrapped tool's name without ever panicking. The recover
// path must not trust the tool it is protecting: a typed-nil or half-built tool
// can panic inside Name() too, and a panic raised inside the deferred recover
// escapes this last line of defence and kills the process.
func (g *guardedTool) safeName() string {
	name := "unknown"
	func() {
		defer func() { _ = recover() }()
		if n := g.CoreTool.Name(); n != "" {
			name = n
		}
	}()
	return name
}

// AcceptsRawInput forwards the wrapped tool's schema-gate opt-out.
//
// The harness finds self-parsing tools with this optional assertion rather than
// through CoreTool (see tool.Spec.RawInput), and guardPanic wraps EVERY tool an
// agent can reach — so without this forwarder the guard would silently re-enable
// schema validation for tools that opted out of it. noa's Compress is the live
// case: its lenient parser exists to repair arguments a provider mangled, and a
// re-enabled gate rejects those bytes before the parser sees them.
func (g *guardedTool) AcceptsRawInput() bool {
	r, ok := g.CoreTool.(interface{ AcceptsRawInput() bool })
	return ok && r.AcceptsRawInput()
}

func (g *guardedTool) Call(ctx context.Context, in json.RawMessage, tc *actool.ToolContext) (res actool.Result, err error) {
	if g == nil || g.CoreTool == nil {
		return actool.Errorf("工具未正确初始化（nil 工具），本次调用已跳过"), nil
	}
	defer func() {
		if r := recover(); r != nil {
			name := g.safeName()
			log.Printf("[tools] %s panic: %v\n%s", name, r, debug.Stack())
			res, err = actool.Errorf(fmt.Sprintf("工具 %s 内部错误：%v（本次调用已失败，可换个参数或改用别的工具）", name, r)), nil
		}
	}()
	return g.CoreTool.Call(ctx, in, tc)
}
