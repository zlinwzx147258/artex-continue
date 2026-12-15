package agent

import "strings"

const (
	PromptModeGeneral  = "general"
	PromptModeSecurity = "security"
	PromptModeShared   = "shared"

	PromptCategoryOrchestration = "orchestration" // goals / planner / worker / mainagent
	PromptCategoryAssistant     = "assistant"     // general_assistant / auto / pentest
	PromptCategoryAutomation    = "automation"    // reporter / retester
	PromptCategoryCustom        = "custom"        // user-created custom agents

	defaultCodeTailWorkDirLabel    = "<DataDir>/tasks/<taskID>"
	defaultCodeTailRunDirLabel     = "<DataDir>/tasks/<taskID>/i<intentID>"
	defaultCodeTailSessionDirLabel = "<DataDir>/sessions/conv-<id>"
)

// CodeTailOptions configures runtime-dependent segments of the code-owned tail preview.
type CodeTailOptions struct {
	TrafficRecording bool   // mirrors server.Manager.TrafficEnabled()
	WorkDirLabel     string // optional override, default "<DataDir>/tasks/<taskID>"
	RunDirLabel      string // optional override, default "<DataDir>/tasks/<taskID>/i<intentID>"
	SessionDirLabel  string // optional override, default "<DataDir>/sessions/conv-<id>"
}

// AgentPromptMeta is the authoritative prompt-management metadata for one agent key.
type AgentPromptMeta struct {
	Key                       string `json:"key"`
	Mode                      string `json:"mode"`                         // general | security | shared
	Category                  string `json:"category"`                     // orchestration | assistant | automation | custom
	HasDefault                bool   `json:"has_default"`                  // true if DefaultPromptForAgent has a built-in default
	SupportsTaskTimeoutWrapup bool   `json:"supports_task_timeout_wrapup"` // true for worker/planner/general_worker/general_planner
	CodeTailPreview           string `json:"code_tail_preview"`            // exact code-owned read-only tail
	CodeTailNotes             string `json:"code_tail_notes"`              // concise explanation of non-editable injected segments
}

// PromptAgentMode classifies an agent key into PromptModeGeneral ("general"),
// PromptModeSecurity ("security"), or PromptModeShared ("shared") for custom agents.
func PromptAgentMode(agentKey string) string {
	key := strings.TrimSpace(agentKey)
	switch key {
	case "general_goals", "general_planner", "general_mainagent", "general_worker", "general_assistant":
		return PromptModeGeneral
	case "goals", "planner", "mainagent", "worker", "auto", "pentest", "reporter", "retester":
		return PromptModeSecurity
	}
	if strings.HasPrefix(key, "general_") {
		return PromptModeGeneral
	}
	return PromptModeShared
}

// PromptModeForAgent is an alias for PromptAgentMode.
func PromptModeForAgent(agentKey string) string {
	return PromptAgentMode(agentKey)
}

// PromptAgentMatchesMode reports whether agentKey should be included under modeFilter.
// Empty or "all" matches every agent; "general" and "security" match their own roles
// plus shared custom agents.
func PromptAgentMatchesMode(agentKey, modeFilter string) bool {
	filter := strings.ToLower(strings.TrimSpace(modeFilter))
	if filter == "" || filter == "all" {
		return true
	}
	if filter != PromptModeGeneral && filter != PromptModeSecurity && filter != PromptModeShared {
		return false
	}
	m := PromptAgentMode(agentKey)
	if filter == PromptModeShared {
		return m == PromptModeShared
	}
	return m == filter || m == PromptModeShared
}

// PromptAgentCategory classifies an agent key into a prompt-management UI group.
func PromptAgentCategory(agentKey string, builtin bool) string {
	switch strings.TrimSpace(agentKey) {
	case "goals", "planner", "mainagent", "worker",
		"general_goals", "general_planner", "general_mainagent", "general_worker":
		return PromptCategoryOrchestration
	case "auto", "pentest", "general_assistant":
		return PromptCategoryAssistant
	case "reporter", "retester":
		return PromptCategoryAutomation
	}
	if !builtin {
		return PromptCategoryCustom
	}
	return PromptCategoryAssistant
}

// DefaultPromptForAgent returns the built-in editable system-prompt template for
// any of the 13 pre-seeded agents (all 11 BuiltinPromptSeeds entries plus reporter
// and retester) without altering BuiltinPromptSeeds().
func DefaultPromptForAgent(agentKey string) (string, bool) {
	key := strings.TrimSpace(agentKey)
	if tmpl, ok := BuiltinPromptSeeds()[key]; ok {
		return tmpl, true
	}
	switch key {
	case "reporter":
		return ReporterDefaultPrompt, true
	case "retester":
		return RetesterDefaultPrompt, true
	default:
		return "", false
	}
}

// CodeTailForAgent returns the exact code-owned, non-editable tail appended at
// runtime for agentKey by calling the live production tail builders directly.
func CodeTailForAgent(agentKey string, opts CodeTailOptions) string {
	workDir := strings.TrimSpace(opts.WorkDirLabel)
	if workDir == "" {
		workDir = defaultCodeTailWorkDirLabel
	}
	runDir := strings.TrimSpace(opts.RunDirLabel)
	if runDir == "" {
		runDir = defaultCodeTailRunDirLabel
	}
	sessDir := strings.TrimSpace(opts.SessionDirLabel)
	if sessDir == "" {
		sessDir = defaultCodeTailSessionDirLabel
	}

	switch strings.TrimSpace(agentKey) {
	case "goals":
		return strings.TrimLeft(goalsScopeTail, "\n")
	case "planner":
		return strings.TrimLeft(artifactStaticSpec()+taskAttachmentSpec()+taskWorkDirSpec(workDir), "\n")
	case "worker":
		return strings.TrimLeft(workerTrafficBlock(opts.TrafficRecording)+workerStaticArtifactSpec()+taskAttachmentSpec()+workerRunDirSpec(runDir), "\n")
	case "mainagent":
		return strings.TrimLeft(artifactStaticSpec()+chatAttachmentSpec()+taskWorkDirSpec(workDir), "\n")
	case "general_goals":
		return ""
	case "general_planner":
		return strings.TrimLeft(generalArtifactStaticSpec()+taskAttachmentSpec()+taskWorkDirSpec(workDir), "\n")
	case "general_worker":
		return strings.TrimLeft(generalWorkerStaticArtifactSpec()+taskAttachmentSpec()+generalWorkerRunDirSpec(runDir), "\n")
	case "general_mainagent":
		return strings.TrimLeft(generalArtifactStaticSpec()+chatAttachmentSpec()+taskWorkDirSpec(workDir), "\n")
	default:
		return strings.TrimLeft(chatStaticWorkDirSpec()+chatAttachmentSpec()+chatSessionWorkDirLine(sessDir), "\n")
	}
}

// CodeTailNotesForAgent returns a concise Chinese explanation of the non-editable
// runtime segments appended after an agent's editable prompt body.
func CodeTailNotesForAgent(agentKey string) string {
	switch strings.TrimSpace(agentKey) {
	case "goals":
		return "任务具备资产库上下文且启用 add_task_scope 时，运行时在正文后自动追加：授权测试资产范围登记规约；不可通过正文编辑移除。"
	case "planner":
		return "运行时在正文后固定追加：任务工作目录落盘规约、图片与附件感知规约；不可通过正文编辑移除。"
	case "worker":
		return "运行时在正文后固定追加：流量工具段（开启流量捕获时）、专属工作目录落盘规约、图片与附件感知规约；不可通过正文编辑移除。"
	case "mainagent":
		return "运行时在正文后固定追加：任务工作目录落盘规约、对话图片与附件感知规约；不可通过正文编辑移除。"
	case "general_goals":
		return "通用模式目标拆解角色无额外代码固定注入段，运行时直接使用渲染后的正文。"
	case "general_planner":
		return "运行时在正文后固定追加：通用模式任务产物落盘规约、图片与附件感知规约；不可通过正文编辑移除。"
	case "general_worker":
		return "运行时在正文后固定追加：通用模式子任务专属目录产物落盘规约、图片与附件感知规约；不可通过正文编辑移除。"
	case "general_mainagent":
		return "运行时在正文后固定追加：通用模式任务产物落盘规约、对话图片与附件感知规约；不可通过正文编辑移除。"
	default:
		return "运行时在正文后固定追加：会话工作目录文件输出规约、对话图片与附件感知规约；不可通过正文编辑移除。"
	}
}

// DescribeAgentPrompt composes the authoritative prompt-management metadata for one agent key.
func DescribeAgentPrompt(agentKey string, builtin bool, opts CodeTailOptions) AgentPromptMeta {
	key := strings.TrimSpace(agentKey)
	_, hasDef := DefaultPromptForAgent(key)
	return AgentPromptMeta{
		Key:                       key,
		Mode:                      PromptAgentMode(key),
		Category:                  PromptAgentCategory(key, builtin),
		HasDefault:                hasDef,
		SupportsTaskTimeoutWrapup: TaskTimeoutWrapupDefault(key) != "",
		CodeTailPreview:           CodeTailForAgent(key, opts),
		CodeTailNotes:             CodeTailNotesForAgent(key),
	}
}
