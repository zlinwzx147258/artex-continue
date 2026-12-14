package agent

// R87 · 装饰器链完整性（特征化，不是"应该通过"的断言）。
//
// 真实装配顺序（agent/assembly.go + server/assembly.go + agent/noa.go）：
//
//	① ToolResolve     → DecorateTool(overriddenTool) → meterTool(meteredTool)   [仅"有 DB 行"的工具]
//	② findingWorkflow → 可能再套一层 DecorateTool
//	③ AugmentTools 收尾 → guardPanic(guardedTool)                              [最外层]
//	④ enableNoa       → opts.Tools = append(..., Compress)                     [在③之后追加]
//
// harness 用【可选接口断言】发现 schema 逃逸门（AcceptsRawInput）。Go 的内嵌【接口】
// 只提升该接口声明的方法，CoreTool 不含 AcceptsRawInput，所以链上任何一层只要
// 内嵌 CoreTool 而不显式转发，最外层就问不到了。
//
// 本文件把三层的当前事实各记一条，供协调者按"谁的位置能改"分派。

import (
	"context"
	"encoding/json"
	"testing"

	actool "github.com/Autumn-27/norma/tool"
)

// r87MeteredLike mirrors server/tool_usage.go's meteredTool exactly: it embeds the
// CoreTool interface and overrides Call only.
type r87MeteredLike struct{ actool.CoreTool }

func (m *r87MeteredLike) Call(ctx context.Context, in json.RawMessage, tc *actool.ToolContext) (actool.Result, error) {
	return m.CoreTool.Call(ctx, in, tc)
}

// agent 层已修（R87 本轮）：DecorateTool 与 guardPanic 都显式转发。
func TestR87AgentLayerWrappersForwardRawInput(t *testing.T) {
	inner := r87RawToolFixture()
	if !r87AcceptsRaw(DecorateTool(inner, "db desc", nil)) {
		t.Fatal("agent.DecorateTool lost AcceptsRawInput")
	}
	if !r87AcceptsRaw(guardPanic(inner)) {
		t.Fatal("agent.guardPanic lost AcceptsRawInput")
	}
}

// server 层未修（不在 R87 的可改文件范围内）：meteredTool 仍然吃掉这个标志。
// 断言的是【当前事实】，所以它今天就通过；一旦 server/tool_usage.go 补上转发，
// 这条会失败并提示把注释与结论一起更新。
func TestR87ServerMeteredWrapperDropsRawInputToday(t *testing.T) {
	inner := r87RawToolFixture()
	metered := &r87MeteredLike{CoreTool: inner}
	if r87AcceptsRaw(metered) {
		t.Fatal("meteredTool now forwards AcceptsRawInput — 更新 R87 报告（server 层已修）")
	}
	// 对照：正因为它不转发，最外层 guardPanic 也问不到（guardPanic 只能看到直接内层）。
	if r87AcceptsRaw(guardPanic(metered)) {
		t.Fatal("guardPanic cannot see through a non-forwarding inner wrapper; assertion is wrong")
	}
}

// 生产可达性：唯一设置 RawInput 的工具是 noa 的 Compress，而它由 enableNoa 在
// AugmentTools 之后 append（见 agent/noa.go / noaadapter.Enable），因此今天既不过
// ①②③ 也不受 guardPanic 保护。这条记录该事实，没有断言"必须通过"。
func TestR87RawInputIsCurrentlyUsedOnlyByCompress(t *testing.T) {
	compressLike := r87RawToolFixture() // 代表 Compress：RawInput=true
	if !r87AcceptsRaw(compressLike) {
		t.Fatal("fixture broken")
	}
	// 经 agent 层两层包装后仍在 → 说明本轮修复对"将来被包装到的 RawInput 工具"生效。
	wrapped := guardPanic(DecorateTool(compressLike, "db desc", nil))
	if !r87AcceptsRaw(wrapped) {
		t.Fatal("agent-layer wrapping still loses the opt-out; R87 的修复没有生效")
	}
}
