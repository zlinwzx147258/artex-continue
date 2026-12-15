package agent

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/guard"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	actool "github.com/Autumn-27/norma/tool"
	"github.com/Autumn-27/norma/transcript"
)

// ChatAgent is the generic, task-independent conversational runner behind the chat
// page. It generalizes MainAgent.Chat: any agent (built-in OR a custom one, by
// key) can be chatted with, multi-turn history resumed from the transcript. It is
// a PURE ASSISTANT — base tools are the SDK DefaultTools (Bash/Read/Write/Edit/
// LS/Glob/Grep) plus whatever skills/MCP the key is made visible; NO pentest
// graph/task context is injected (that stays exclusive to MainAgent).
type ChatAgent struct {
	prov            llm.Provider
	model           string
	workDir         string
	tx              *transcript.Store
	window          int
	proxyAddr       string
	proxyCACert     string
	egressProxyAddr string
	noProxy         string
	disableEnvProxy bool
	webSearch       WebSearchOpts
	guard           *guard.Guard // optional; nil disables intercept hooks for chat
	nonStreamingFn  func() bool  // resolver: use non-streaming (Complete) path? (nil = streaming)
	noaEnabledFn    func() bool  // resolver: use experimental noa compaction? (nil = off)
	maxTokensFn     func() int   // resolver: per-reply output cap (nil/0 = send no cap)
}

func NewChatAgent(prov llm.Provider, model, workDir string, tx *transcript.Store, window int) *ChatAgent {
	return &ChatAgent{prov: prov, model: model, workDir: workDir, tx: tx, window: window}
}

// SetNonStreaming wires a resolver deciding whether chat runs use the
// non-streaming model path (true = non-streaming). nil/unset = streaming.
func (c *ChatAgent) SetNonStreaming(fn func() bool) { c.nonStreamingFn = fn }

func (c *ChatAgent) nonStreaming() bool { return c.nonStreamingFn != nil && c.nonStreamingFn() }

// SetNoaEnabled wires a resolver deciding whether chat runs use the experimental
// noa context-compression mechanism. nil/unset = off (built-in compaction). Read
// per run so the settings toggle takes effect without rebuilding the agent.
func (c *ChatAgent) SetNoaEnabled(fn func() bool) { c.noaEnabledFn = fn }

// SetMaxTokens wires a resolver for the per-reply output cap. nil/unset or 0 =
// send no cap and let the endpoint decide. Read per run, like nonStreaming.
func (c *ChatAgent) SetMaxTokens(fn func() int) { c.maxTokensFn = fn }

func (c *ChatAgent) maxTokens() int {
	if c.maxTokensFn == nil {
		return 0
	}
	return c.maxTokensFn()
}

// SetProxy points the chat agent's WebFetch/Bash at the recording proxy plus the
// CA cert it trusts (empty addr = direct). Kept for parity with the other agents.
func (c *ChatAgent) SetProxy(addr, caCert string) {
	c.proxyAddr, c.proxyCACert = addr, caCert
	c.egressProxyAddr, c.noProxy, c.disableEnvProxy = "", "", false
}

// SetProxyConfig configures full proxy/egress/NO_PROXY/direct settings for this
// chat agent, preserving EgressProxyAddr for general_* agents when MITM capture is on.
func (c *ChatAgent) SetProxyConfig(cfg ProxyConfig) {
	c.proxyAddr = cfg.ProxyAddr
	c.proxyCACert = cfg.ProxyCACert
	c.egressProxyAddr = cfg.EgressProxyAddr
	c.noProxy = cfg.NoProxy
	c.disableEnvProxy = cfg.DisableEnvProxy
}

func (c *ChatAgent) proxyConfig() ProxyConfig {
	return ProxyConfig{
		ProxyAddr:       c.proxyAddr,
		ProxyCACert:     c.proxyCACert,
		EgressProxyAddr: c.egressProxyAddr,
		NoProxy:         c.noProxy,
		DisableEnvProxy: c.disableEnvProxy,
	}
}

// SetWebSearch selects the web_search backend for the chat agent (off by default).
func (c *ChatAgent) SetWebSearch(o WebSearchOpts) { c.webSearch = o }

// SetGuard attaches a guard (with user-configured intercept rules) to this chat
// agent. Must be called before Chat; safe to call multiple times.
func (c *ChatAgent) SetGuard(g *guard.Guard) { c.guard = g }

// chatStaticWorkDirSpec is the static, cross-session shared file-output rule
// placed ahead of per-session workDir so different chat threads (including
// triggered reporter/retester conversations) share the static system prefix.
func chatStaticWorkDirSpec() string {
	return "\n\n**文件输出规约**：需要写文件时，一律写到当前会话工作目录（默认 CWD，相对路径即落在这里）——不要写 /tmp 或其他绝对路径。"
}

// chatSessionWorkDirLine renders the per-session concrete directory line placed
// AFTER static instructions, chatAttachmentSpec, FindingGuidance, and
// <available-deferred-tools>.
func chatSessionWorkDirLine(workDir string) string {
	if strings.TrimSpace(workDir) == "" {
		return ""
	}
	return "\n\n当前会话工作目录：" + workDir + "（默认 CWD，相对路径即落在这里，也可用该绝对路径）。"
}

// chatWorkDirSpec returns a working-directory notice appended to every chat
// agent's system prompt. Mirrors artifactSpec but without pentest-specific
// wording ("payload", "抓响应体") that would be odd in a general assistant.
func chatWorkDirSpec(workDir string) string {
	return chatStaticWorkDirSpec() + chatSessionWorkDirLine(workDir)
}

// chatAttachmentSpec is the code-owned attachment notice appended to every chat
// agent's system prompt, beside chatWorkDirSpec.
//
// Why it exists (R88, closing 目标③): the upload path puts BYTES on disk and lists
// only PATHS in the user message (server/chatupload.go composeAgentMessage) — the
// pictures themselves travel nowhere until the model calls Read, which returns an
// image content block (third_party/norma/tool/files.go). Read's own description
// already says it can return images, so the per-turn tool surface was never the
// gap; the SYSTEM prompt was: no role said "an attachment may be a picture, and a
// picture you did not Read is a picture you never saw". R65's negative control
// showed the failure mode exactly — manifest present, Read skipped, zero
// `data:image/` in the outbound body while the user believed the image was sent,
// because "需要时用 Read/Bash 查看" reads as optional for anyone who judged the
// picture unnecessary. The wording below is therefore imperative and names the
// label composeAgentMessage actually emits, so the two cannot drift.
//
// It is appended AFTER rendering, not seeded into agent_prompts: the body is
// DB-editable and this notice must hold for every existing row too
// (SeedPromptIfEmpty only inserts on first boot), and a code tail cannot be edited
// away — the same reason artifactSpec/chatWorkDirSpec live here.
//
// F370 (R361 P0-1) changed the contract this notice describes: the pixels now ride
// WITH the message (server/chatupload.go turnImages → llm.WithTurnImages → each
// adapter's buildBody), so the model usually HAS the picture before it reads a word
// of this paragraph. The old text — "清单只有路径、不含像素，必须调用 Read" — became
// false the moment that landed, and a prompt that tells the model to mandate a Read
// for pixels it already holds spends a tool call on nothing. So the notice now
// describes both shapes, in the order they occur: the pixels arrived with the turn
// unless the turn itself says they were withheld (that is where the vision gate
// speaks, because only the adapter knows the model), and the manifest is the path
// list that Read/Bash still addresses.
func chatAttachmentSpec() string {
	return "\n\n**附件与图片**：用户消息里若列出《用户上传的附件》，那是路径清单；标着【图片附件】的画面通常已随该条消息一并送达（图片在消息里，不必再调用 Read）。若该条消息明确写着图片【未能随本条消息送达】（当前模型不支持图片输入），则那几张图你看不到——不要猜测画面内容，如实告知用户换用支持视觉的模型或重发；此时可用 Read 尝试打开该路径。未标注为图片的其余附件，按需 Read/Bash 查看。"
}

// chatSystem renders the DB-managed prompt body for agentKey. Custom agents have
// no per-key in-code default, so DefaultAssistantPrompt is the render fallback.
func chatSystem(agentKey, dataDir, workDir string) string {
	body, _ := chatSystemReport(agentKey, dataDir, workDir)
	return body
}

// chatSystemReport is chatSystem plus the RenderInfo for the render, so the caller
// can tell the user when their configured prompt did NOT take effect.
//
// This path is shared by EVERY conversation agent — the chat page's conversational
// keys AND task-specific keys (planner/mainagent/goals), because a conversation row
// may carry any agent key and server.runConversationSync hands it straight here.
// Those task agents' seeded templates reference {{.Goal}}, which chatVars does not
// carry: rendering therefore failed on EVERY turn and silently substituted
// DefaultAssistantPrompt, so "planner 定制模板失效" was invisible (R60). The variable
// mismatch itself is why the report exists; surfacing it is what makes it fixable.
// chatStaticSystemReport builds the session-independent static prefix (body +
// static file-output rule + attachment notice) so ChatAgent.Chat can place the
// per-session working directory AFTER FindingGuidance and <available-deferred-tools>.
func chatStaticSystemReport(agentKey, dataDir string) (string, RenderInfo) {
	def := DefaultAssistantPrompt
	if agentKey == "general_assistant" {
		def = generalAssistantDefaultTmpl
	}
	body, info := renderSystemReport(agentKey, def, chatVars{DataDir: dataDir, Now: nowStr()})
	return body + chatStaticWorkDirSpec() + chatAttachmentSpec(), info
}

func chatSystemReport(agentKey, dataDir, workDir string) (string, RenderInfo) {
	staticBody, info := chatStaticSystemReport(agentKey, dataDir)
	return staticBody + chatSessionWorkDirLine(workDir), info
}

// emitPromptNotice records a prompt-degradation notice as an agent step. IsError
// makes the existing transcript UI render it red (transcript.tsx keys off
// is_error), so the user sees "your configured prompt is not in effect" in the
// conversation itself instead of having to find the backend log. Worker is left to
// the caller's own tagging; a nil emit (task-less/background callers) degrades to
// the log line renderSystemReport already wrote.
func emitPromptNotice(emit func(db.Activity), agentKey, summary, detail string) {
	if emit == nil {
		return
	}
	emit(db.Activity{Worker: agentKey, Kind: "text", IsError: true, Summary: summary, Detail: detail})
}

// chatVars carries the runtime variables a conversation agent's prompt may
// reference. DataDir (server data root) + Now (server wall-clock, refreshed each
// turn) are the universal ones. The task-scoped fields below exist because a
// conversation row can carry ANY agent key — the chat path is not restricted to
// conversational agents (server.runConversationSync hands every conversation's
// agent_key straight here) — and the seeded built-in templates for the
// orchestration agents reference them: planner/mainagent use {{.Goal}}, goals uses
// {{.EngagementDescription}}. The union is deliberate: it is the only variable set
// under which "what the agent editor shows" and "what actually runs" agree for
// every key. A chat turn has no task behind it, so those fields render as empty
// rather than failing the template — an empty value still applies the operator's
// own wording, whereas a failed render silently replaced it with
// DefaultAssistantPrompt (R60: planner's configured prompt never took effect and
// nothing said so). A {{.X}} outside this set still fails and falls back.
type chatVars struct {
	DataDir, Now string
	// Task-scoped (empty on a plain chat turn; see the type comment).
	Goal                  string // planner/mainagent: task goal
	Scope                 string // planner: engagement scope
	AssetSummary          string
	FindingsSummary       string
	ProxyAddr, WorkerName string // worker
	EngagementDescription string // goals
}

// chatRunInfo stamps this conversation's session id onto the caller's run
// attribution. It INHERITS every outer field (TaskID/ExplorationID/IntentID) and
// only overrides SessionID: the P3 trigger queue runs a task-scoped conversation
// through this same chat path (see server.runConversationSync), and replacing the
// whole struct would drop that attribution — leaving a genuinely task-owned run
// indistinguishable from an unattributed chat, which attribution-checked tools
// (finding traffic evidence writes) then refuse. It also keeps side questions
// working (attachSideCapture needs ExplorationID/IntentID when SessionID is not a
// "conv-<id>" chat session). A plain platform chat turn arrives with no outer
// RunInfo, so every inherited field stays 0/empty by design.
func chatRunInfo(ctx context.Context, sessionID string) RunInfo {
	ri := RunInfoFrom(ctx)
	ri.SessionID = sessionID
	return ri
}

// chatSessionIDError rejects a session id that could escape <workDir>/sessions/.
// The id names three paths — the session directory, the transcript file
// (Store.MainPath → "<id>.jsonl") and the noa archive directory — so only a plain
// single path element is accepted: no separators, no ""/"."/"..", no drive or UNC
// volume, no NUL. Chat is exported, so this is enforced at the boundary rather
// than trusting each caller (in-tree callers pass "conv-<id>" from convSessionID).
func chatSessionIDError(sessionID string) error {
	bad := sessionID == "" || sessionID == "." || sessionID == ".." ||
		strings.ContainsAny(sessionID, `/\`) || strings.ContainsRune(sessionID, 0) ||
		filepath.IsAbs(sessionID) || filepath.VolumeName(sessionID) != "" ||
		filepath.Base(sessionID) != sessionID
	if bad {
		return fmt.Errorf("非法会话 ID %q：会话 ID 只能是单个路径片段（不得为空、不得含 / \\ .. 或盘符）", sessionID)
	}
	return nil
}

// Chat runs ONE turn of a conversation with the agent identified by agentKey,
// resuming prior history keyed by sessionID. maxTurns is the per-turn agent step
// budget (0 = unlimited). maxDuration is the wall-clock run budget per turn
// (0 = unlimited); the timer resets each time Chat is called, so a new user
// message always starts a fresh countdown. webSearch gates network search for
// THIS agent (the global backend/key still come from the chat agent's config,
// but each agent decides on/off). emit receives each execution step (thinking /
// tool_use / tool_result / text / result), tagged with the agent key as the
// worker lane.
func (c *ChatAgent) Chat(ctx context.Context, agentKey, sessionID, message string, maxTurns int, maxDuration time.Duration, webSearch bool, emit func(db.Activity)) (string, error) {
	// F38/OCR-3322: Chat is EXPORTED and the id goes straight into filepath.Join,
	// so a caller passing ".." or a path separator would read/write outside
	// <workDir>/sessions/ — and the same id is reused for the transcript path
	// (Store.MainPath) and the noa archive directory, so one bad id leaks into
	// three directories. Every in-tree caller passes "conv-<id>" (already built by
	// convSessionID from a validated int64), so this is unreachable today; it is a
	// strict hardening of the exported API rather than a fix for a live bug.
	if err := chatSessionIDError(sessionID); err != nil {
		return "", err
	}

	// gate the global web-search opts by this agent's own flag.
	ws := c.webSearch
	if !webSearch {
		ws.Enabled = false
	}

	// Per-session working directory: <workDir>/sessions/<sessionID>/
	// Isolates file writes across conversations, mirroring how workers use i<intentID>/.
	sessionWorkDir := filepath.Join(c.workDir, "sessions", sessionID)
	_ = os.MkdirAll(sessionWorkDir, 0o755)
	ctx = intercept.WithReviewWorkingDirectory(ctx, sessionWorkDir)

	// Pure assistant: DefaultTools as the base; AugmentTools layers in the key's
	// visible skills/MCP and lets the DB tools table filter/override. DefaultTools
	// have no tools-table rows, so they always pass through.
	base := actool.DefaultTools()
	ctx = WithRunInfo(ctx, chatRunInfo(ctx, sessionID))
	tools, def, cleanup := AugmentTools(ctx, agentKey, base)
	defer cleanup()

	staticBody, promptInfo := chatStaticSystemReport(agentKey, c.workDir)
	system, boundary := deferredSystemWithSuffix(staticBody, chatSessionWorkDirLine(sessionWorkDir), def)
	// A stored/shipped template that failed to render is a silent loss of the
	// operator's configuration. Publish it on the SAME emit channel every other step
	// uses, so it lands in the conversation's activity list (the transcript page) and
	// not only in the backend log — the R60 degradation was invisible precisely
	// because the log line was the only trace. Emitted BEFORE the run so it is the
	// turn's first step, above whatever the fallback prompt then produces.
	if summary, detail := PromptDegradeNotice(promptInfo); summary != "" {
		emitPromptNotice(emit, agentKey, summary, detail)
	}
	general := strings.HasPrefix(agentKey, "general_")
	tools, bashEnv := appendAgentNetworkTools(tools, c.proxyConfig(), general, ws)
	opts := agentcore.Options{
		Provider:        c.prov,
		SystemPrompt:    system,
		DynamicBoundary: boundary,
		Tools:           tools,
		DeferredTools:   def.Deferred,
		UnlockSet:       def.Unlock,
		PermissionMode:  permission.ModeBypass,
		BashEnv:         bashEnv, // Bash 子命令默认走代理 + NO_PROXY + 信任 CA（或显式清空环境代理）
		WorkingDir:      sessionWorkDir,
		MaxTurns:        maxTurns,
		MaxDuration:     maxDuration,
		Compaction:      compactionConfig(c.window),
		Todos:           actool.NewTodoStore(),
		// large tool output spills to cmd-output/ under the session dir.
		// 截断上限用 SDK 默认(tool.Capture 的 30000 字符)。
		ToolOutputDir: filepath.Join(sessionWorkDir, "cmd-output"),
		// 命中预算(步数)→ SDK 跑收尾:输出一句总结。Prompt 与收尾轮数按本 agent key 后台可编辑
		// (自定义 agent 各自一份;留空/0 用通用默认:10 轮)。
		Settlement:   wrapupSettlement(agentKey, nil),
		NonStreaming: c.nonStreaming(), // 该 profile 选非流式时走 Provider.Complete
		MaxTokens:    c.maxTokens(),    // 0 = 不发上限,由服务端默认值决定
	}
	if c.guard != nil {
		opts.Hooks = c.guard.Hooks()
	}
	if c.tx != nil { // persist raw human↔AI conversation; one accumulating file per thread
		opts.Transcript = c.tx
		opts.SessionID = sessionID
	}
	// 实验功能:开启后由 noa 接管上下文压缩(归档集中在 <workDir>/noa/<SessionID> 下,持久)。
	enableNoa(&opts, c.noaEnabledFn, c.workDir, "chat-"+sessionID, noaWarn("chat-"+sessionID))
	ctx = attachSideCapture(ctx, &opts)
	s := agentcore.NewSession(opts)
	defer s.Close()
	// reload prior conversation so the agent has context across turns (each Chat is
	// a fresh session). First turn: no file yet → Resume loads nothing and proceeds.
	if c.tx != nil {
		_ = s.Resume(sessionID)
	}
	// re-unlock skill-gated MCPs from prior Skill() calls in the reloaded history so
	// revealed tools stay callable across the fresh session.
	seedUnlockFromHistory(s.Messages(), def.UnlockSkill)
	text, _, err := captureRunSession(ctx, s, message, func(r db.Activity) {
		if emit != nil {
			r.Worker = agentKey
			emit(r)
		}
	})
	return text, err
}
