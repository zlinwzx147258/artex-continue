package agent

import (
	"bytes"
	"log"
	"text/template"
	"time"
)

// PromptOverride, if set, returns the stored system-prompt template for an agent
// key and whether one exists. The server wires it to the PG agent_prompts table.
// When nil or no override exists, agents use their built-in default prompt — so
// behavior is identical until a user edits a prompt in the UI.
var PromptOverride func(agentKey string) (string, bool)

// Prompt-variable structs — fields mirror each agent's catalog (docs §5a) so a
// user template referencing a catalog variable renders; referencing anything else
// fails template execution and falls back to the built-in default.
type PlannerVars struct{ Goal, Scope, AssetSummary, DataDir, Now string }
type WorkerVars struct{ ProxyAddr, WorkerName, DataDir, Now string }
type MainVars struct{ Goal, AssetSummary, FindingsSummary, DataDir, Now string }
type GoalsVars struct{ EngagementDescription, DataDir, Now string }

// nowClock is the wall-clock source used by nowStr; overridable in tests.
var nowClock = time.Now

// nowStrAt formats t at hour granularity ("2006-01-02 15:00 MST") so custom
// prompts referencing {{.Now}} retain hour-level elapsed-time awareness without
// busting 100% of the LLM KV prefix cache on every turn, wake, or resume.
func nowStrAt(t time.Time) string { return t.Format("2006-01-02 15:00 MST") }

// nowStr is the server-local hour-bucketed wall-clock string exposed as the
// universal {{.Now}} prompt variable. Coarse hour bucketing keeps SystemPrompt
// byte-identical across turns/wakes/parallel workers within the same hour while
// still supporting hour-scale elapsed-time reasoning.
func nowStr() string { return nowStrAt(nowClock()) }

// renderSystem returns the rendered system-prompt BODY (段 [A]) for agentKey.
// Precedence: the DB-stored template (if any) over the built-in default template
// (def). BOTH are Go templates now — the built-in default is seeded into the DB
// verbatim, so the two paths render identically until a user edits the prompt.
// Rendering always runs (def used to be pre-substituted plain text; it is now a
// {{.Var}} template like the DB one). On any render error we fall back to the
// default template, then to the raw default string — an agent never starts with a
// half-rendered prompt. Callers append the code-owned tail (trafficTool / 中间产物
// 输出规约) AFTER this, so those can't be edited away via the DB body.
func renderSystem(agentKey, def string, vars any) string {
	out, _ := renderSystemReport(agentKey, def, vars)
	return out
}

// RenderInfo records HOW a system prompt was produced, so a caller can tell a
// normal render from a silent degradation. renderSystem must stay available (an
// agent may never start half-rendered), but discarding a stored template means the
// operator's configured prompt is NOT in effect — and nothing in the product used
// to say so. Returning this alongside the text lets the caller surface it where the
// user actually looks (R60: the conversation path rendered planner's seeded default
// with a var set that lacked {{.Goal}}, so every turn fell back to the generic
// assistant prompt with no trace beyond a log line).
type RenderInfo struct {
	AgentKey  string
	FromDB    bool  // a stored (user-editable) template was selected
	DBBroken  bool  // …and it failed to execute, so it was discarded
	DBErr     error // why it was discarded (nil unless DBBroken)
	DefBroken bool  // the built-in default failed too — raw template text was returned
	DefErr    error
}

// Degraded reports whether the returned prompt is NOT what the operator configured,
// i.e. a stored template (or even the built-in default) failed to render.
func (i RenderInfo) Degraded() bool { return i.DBBroken || i.DefBroken }

// PromptDegradeNotice renders a RenderInfo as the user-facing (summary, detail)
// pair a caller can publish — into a conversation's activity stream, a task warning
// or a log. Kept here, next to the classification, so every surface words a given
// degradation the same way and the wording is unit-testable without a DB.
func PromptDegradeNotice(i RenderInfo) (summary, detail string) {
	if !i.Degraded() {
		return "", ""
	}
	switch {
	case i.DBBroken && i.DefBroken:
		summary = "库内提示词模板渲染失败，回退内置默认也失败，已使用未渲染原文（定制提示词未生效）"
		detail = "agent=" + i.AgentKey + "\n库内模板报错: " + i.DBErr.Error() +
			"\n内置默认模板报错: " + i.DefErr.Error()
	case i.DefBroken:
		summary = "内置默认提示词模板渲染失败，已使用未渲染原文"
		detail = "agent=" + i.AgentKey + "\n内置默认模板报错: " + i.DefErr.Error()
	default:
		summary = "库内提示词模板渲染失败，已回退内置默认（定制提示词未生效）"
		detail = "agent=" + i.AgentKey + "\n库内模板报错: " + i.DBErr.Error() +
			"\n处理：到「系统 → Agent → " + i.AgentKey + "」检查模板里引用的变量是否在该 agent 的变量表内。"
	}
	return summary, detail
}

// renderSystemReport is renderSystem plus the RenderInfo explaining the outcome.
// Precedence and fallback are unchanged from renderSystem: DB template → built-in
// default template → raw default string.
func renderSystemReport(agentKey, def string, vars any) (string, RenderInfo) {
	info := RenderInfo{AgentKey: agentKey}
	tmpl := def
	if PromptOverride != nil {
		if t, ok := PromptOverride(agentKey); ok && t != "" {
			tmpl = t
			info.FromDB = true
		}
	}
	if out, err := renderTmpl(tmpl, vars); err == nil {
		return out, info
	} else if info.FromDB {
		info.DBBroken, info.DBErr = true, err
		// DB 模板渲染失败过去只表现为「用户改了提示词但 agent 行为没变」，运维无从
		// 发现 agent_prompts 里已损坏的模板（越界变量、语法错误）。这里留痕，并写清
		// 该去哪里修——只报「回退内置默认」的话，看日志的人不知道该动什么。
		log.Printf("[prompt] agent=%s 的库内模板渲染失败，回退内置默认（该 agent 的定制提示词本次未生效，请到「系统 → Agent → %s」修正模板）: %v",
			agentKey, agentKey, err)
	}
	// DB template broke (e.g. references an out-of-catalog var) → code default.
	if out, err := renderTmpl(def, vars); err == nil {
		return out, info
	} else {
		info.DefBroken, info.DefErr = true, err
		// 内置默认模板也渲染失败：此时返回原文会让模型收到带 {{.Var}} 占位符的提示词。
		// 无法渲染成纯文本（def 本身就是模板），但必须留下可诊断的记录。
		log.Printf("[prompt] agent=%s 的内置默认模板也渲染失败，返回未渲染原文: %v", agentKey, err)
	}
	return def, info
}

// taskAttachmentSpec is the code-owned attachment notice for the TASK agents
// (planner / worker), mirroring chat.go's chatAttachmentSpec.
//
// Why it exists (F143's residual gap): the task-creation UI folds uploaded files'
// ABSOLUTE paths into the task DESCRIPTION (web tasks/page.tsx appendUploads), and
// that description does reach both agents — planner via graphOverviewData's
// task.description, worker the same way — but neither prompt said a path may be a
// PICTURE. The manifest carries paths only, so a picture reaches the model only when
// the model calls Read; R65's negative control is the failure: manifest present, Read
// skipped, zero `data:image/` outbound, because "可用 Read/Bash 按路径打开" reads as
// optional to anyone who judged the picture unnecessary. The wording names the exact
// label appendUploads emits, so the two cannot drift.
//
// The goals (decomposition) agent deliberately does NOT get this tail: DecomposeGoals
// wires only set_goals/set_constraints/add_task_scope, so it has no Read tool and the
// notice would name a call it cannot make.
//
// Code-owned and appended AFTER rendering (like artifactSpec): the body is DB-editable
// and this must hold for every existing row too — SeedPromptIfEmpty only inserts on
// first boot — and a code tail cannot be edited away.
//
// F370 (R361 P0-1) reworded it for the same reason chatAttachmentSpec was reworded:
// the pixels now travel WITH the message (server turnImages → llm.WithTurnImages →
// the adapters), so "清单只有路径、不含像素 / 必须调用 Read" became false and would
// make the model spend a call reading a picture it already holds. The withheld case
// (a model the vision gate has proven blind) is stated by the ADAPTER — only it knows
// the model — so this tail points the model at that notice rather than duplicating it.
func taskAttachmentSpec() string {
	return "\n\n**附件与图片**：任务描述里若列出【上传文件（绝对路径）】清单，那是路径清单；标着【图片附件】的画面通常已随用户消息一并送达（图片在消息里，不必再调用 Read）。若消息里明确写着图片【未能随本条消息送达】（当前模型不支持图片输入），则那几张图你看不到——不要猜测画面内容，如实说明需要换用支持视觉的模型；此时可用 Read 尝试打开该路径。未标注为图片的其余附件，按需 Read/Bash 查看。"
}

func renderTmpl(tmpl string, vars any) (string, error) {
	t, err := template.New("p").Option("missingkey=error").Parse(tmpl)
	if err != nil {
		return "", err
	}
	var b bytes.Buffer
	if err := t.Execute(&b, vars); err != nil {
		return "", err
	}
	return b.String(), nil
}
