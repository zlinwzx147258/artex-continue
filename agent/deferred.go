package agent

import (
	"encoding/json"
	"strings"

	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
)

// deferredSystem builds an agent's system-prompt segments and cache boundary from
// its DeferredInfo. When globally-available MCP tools are present, their names + a
// "prefer core tools" instruction render into a <available-deferred-tools> block
// placed as the LAST system-prompt segment, with DynamicBoundary set so the whole
// (session-fixed) system prompt — including the block — is cached (design doc
// §2.1 / C1). Skill-gated MCP names are NOT in this block; they surface when their
// skill loads. Returns a single plain segment + boundary 0 when there is no global
// block to add.
func deferredSystem(sysText string, def DeferredInfo) (system []string, boundary int) {
	return deferredSystemWithSuffix(sysText, "", def)
}

// deferredSystemWithSuffix lays out the system prompt in strict prefix-cache
// stability order:
//
//  1. staticSys + def.FindingGuidance  (shared across tasks/workers/sessions)
//  2. <available-deferred-tools> block (when global deferred MCP tools exist)
//  3. dynamicSuffix                    (per-worker runDir/intent/assets or per-session workDir)
//
// DynamicBoundary is positioned immediately after the shared static segment(s)
// so both OpenAI/DeepSeek automatic prefix caches and Anthropic explicit cache
// breakpoints reuse 100% of the shared static prefix before diverging on the
// trailing per-worker / per-session suffix.
func deferredSystemWithSuffix(staticSys, dynamicSuffix string, def DeferredInfo) (system []string, boundary int) {
	staticSys += def.FindingGuidance
	block := actool.RenderDeferredToolsBlock(def.GlobalNames)
	suffix := strings.TrimLeft(dynamicSuffix, "\n")
	if suffix == "" {
		if block == "" {
			return []string{staticSys}, 0
		}
		system = []string{staticSys, block}
		return system, len(system)
	}
	if block == "" {
		return []string{staticSys, suffix}, 1
	}
	return []string{staticSys, block, suffix}, 2
}

// seedUnlockFromHistory replays prior Skill() invocations in the conversation so
// their skill-gated MCPs are re-unlocked on a resumed session (design doc C2). The
// main agent builds a fresh session each turn; its in-memory unlock set would
// otherwise reset, leaving the model able to see a skill-revealed tool name yet
// unable to call it. No-op when unlockSkill is nil (no deferred tools).
//
// 只回放【确实成功执行】的 Skill 调用：真正解锁发生在 Skill 工具执行时，一个被拒绝/
// 报错的调用从未解锁过任何东西。早期版本只看 tool_use 名字，把失败的调用也当成功回放。
// 取不到对应 tool_result 时（历史被压缩裁剪等）仍按可解锁处理——这是本函数存在的意义，
// 宁可多解锁也不能让已揭示的工具变成不可调用。
func seedUnlockFromHistory(msgs []llm.Message, unlockSkill func(string)) {
	if unlockSkill == nil {
		return
	}
	failed := map[string]bool{}
	for _, m := range msgs {
		for _, b := range m.Content {
			if b.Type == llm.BlockToolResult && b.IsError && b.ToolUseID != "" {
				failed[b.ToolUseID] = true
			}
		}
	}
	for _, m := range msgs {
		for _, b := range m.ToolUses() {
			if b.Name != "Skill" {
				continue
			}
			if b.ID != "" && failed[b.ID] {
				continue // 该次 Skill 调用以错误结束，其门控工具从未解锁
			}
			var in struct {
				Name string `json:"name"`
			}
			if json.Unmarshal(b.Input, &in) == nil && in.Name != "" {
				unlockSkill(in.Name)
			}
		}
	}
}
