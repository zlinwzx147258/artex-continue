// Package agentcore is the public entry point of the SDK. It aggregates the
// provider, tools, permission policy, and hooks into a stateful Session whose
// Prompt method streams the agent loop as a range-over-func iterator. The SDK
// injects no preset system prompt: the host controls it entirely via
// Options.SystemPrompt (design decision 1).
package agentcore

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log"
	"strings"
	"time"

	"github.com/Autumn-27/norma/compaction"
	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/memory"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/plan"
	"github.com/Autumn-27/norma/skill"
	"github.com/Autumn-27/norma/tool"
	"github.com/Autumn-27/norma/transcript"
)

// Options configures a Session (FR-07).
type Options struct {
	// Provider is the LLM backend (any Anthropic- or OpenAI-format endpoint, or
	// a custom implementation).
	Provider llm.Provider

	// SystemPrompt is the host-controlled system prompt, in segments. The SDK
	// injects nothing of its own. AppendSystemPrompt is added after it (e.g. for
	// SDK-managed dynamic context). DynamicBoundary marks the cacheable prefix.
	SystemPrompt       []string
	AppendSystemPrompt []string
	DynamicBoundary    int

	// Tools the agent may call. Defaults to tool.DefaultTools().
	Tools []tool.CoreTool

	// DeferredTools names tools whose schemas are withheld from the model (only
	// their names surface, e.g. via tool.RenderDeferredToolsBlock placed in the
	// system prompt). They stay callable through the auto-added ExecuteExtraTool
	// after discovery via SearchExtraTools. When non-empty the SDK auto-adds those
	// two access tools. Empty = classic behavior (all tool schemas sent).
	DeferredTools []string
	// UnlockSet gates which deferred tools are currently callable via
	// ExecuteExtraTool. Nil + non-empty DeferredTools → the SDK seeds one with all
	// DeferredTools unlocked. Hosts doing skill-gated disclosure pass their own set
	// (seeded with the globally-available subset) and Add() to it when a skill loads.
	UnlockSet *tool.UnlockSet

	// Permission policy.
	CanUseTool      permission.CanUseTool
	AllowedTools    []string
	DisallowedTools []string
	PermissionMode  permission.Mode

	// Hooks is optional lifecycle instrumentation (Phase 3).
	Hooks harness.HookRunner

	// Compaction, when non-nil, enables automatic context-window management,
	// summarizing with the same Provider. Ignored when Compactor is set.
	Compaction *compaction.Config

	// Compactor lets the host take over context management entirely. Setting it
	// means "I manage the context myself": the built-in Compaction is IGNORED.
	// The two are mutually exclusive — the session holds a single compactor, so
	// they can never both run.
	//
	// A Compactor that also implements harness.ContextView builds the request
	// message array itself, replacing llm.MessagesForAPI.
	Compactor harness.Compactor

	// OnWarn, when set, receives configuration warnings raised while building the
	// session — misconfigurations the SDK works around rather than rejecting. The
	// SDK writes nothing to stdout/stderr on its own, so a host that wants to see
	// these must wire them somewhere (log.Printf, a structured logger, a test
	// buffer). Called synchronously during NewSession.
	OnWarn func(string)

	// Plan, when non-nil, enables plan mode (read-only exploration → approval →
	// implementation) with EnterPlanMode/ExitPlanMode tools.
	Plan *PlanOptions

	// Memory, when non-nil, enables persistent long-term memory with
	// RecallMemory/RecordMemory tools and optional auto-injection.
	Memory *MemoryOptions

	// Skills, when non-nil, exposes a Skill tool for invoking named procedures.
	Skills *skill.Registry

	// EnableWebFetch adds the network-facing WebFetch tool (permission-gated).
	EnableWebFetch bool
	// WebFetchProxy, when set, routes WebFetch requests through this http(s) proxy
	// URL (e.g. a recording/intercepting proxy). Empty = direct connection.
	WebFetchProxy string
	// WebFetchCACert is a path to a PEM CA cert WebFetch adds to the system trust
	// pool — verifies HTTPS through a MITM proxy without disabling TLS (preferred
	// over WebFetchInsecureTLS).
	WebFetchCACert string
	// WebFetchInsecureTLS skips TLS verification for WebFetch (curl -k). Blunt
	// fallback when no CA cert is available; prefer WebFetchCACert.
	WebFetchInsecureTLS bool
	// EnableWebSearch adds the network-facing web_search tool (permission-gated).
	EnableWebSearch bool
	// WebSearchBackend selects the search backend: "ddgs" (DuckDuckGo, no key),
	// "brave-free" (Brave Search API), "tavily" (Tavily Search API), or
	// "deepseek" (DeepSeek's server-side search). Empty defaults to "ddgs".
	WebSearchBackend string
	// BraveSearchAPIKey authenticates the "brave-free" backend. Required only when
	// WebSearchBackend == "brave-free".
	BraveSearchAPIKey string
	// TavilySearchAPIKey authenticates the "tavily" backend. Required only when
	// WebSearchBackend == "tavily".
	TavilySearchAPIKey string
	// DeepSeekSearch* configure the "deepseek" backend, which has no search API
	// of its own: it spends one call on DeepSeek's Anthropic-format messages
	// endpoint per search (the web_search_20250305 server tool). BaseURL must be
	// the Anthropic-format root — DeepSeek's OpenAI-format endpoint rejects
	// server tools. All three are required when WebSearchBackend == "deepseek".
	DeepSeekSearchBaseURL string
	DeepSeekSearchAPIKey  string
	DeepSeekSearchModel   string
	// WebSearchProxy, when set, routes web_search requests through this http(s)
	// proxy URL — useful when the search endpoint is only reachable via a proxy.
	WebSearchProxy string
	// WebSearchCACert / WebSearchInsecureTLS mirror the WebFetch TLS options for
	// web_search when it runs through a MITM/recording proxy (prefer the CA cert).
	WebSearchCACert      string
	WebSearchInsecureTLS bool
	// Todos, when non-nil, adds the TodoWrite tool backed by this store, letting
	// the host observe the agent's plan/progress via Todos.List().
	Todos *tool.TodoStore
	// AskUser, when non-nil, adds the AskUserQuestion tool so the agent can pause
	// a long task to ask the user a structured multiple-choice question.
	AskUser tool.AskUserFunc

	// SystemReminderFunc, when set, is called before each Prompt and its return
	// value is included in the <system-reminder> prepended to the conversation.
	// The SDK always injects today's date into the reminder regardless of whether
	// this is set. Return "" to include only the date.
	SystemReminderFunc func() string

	MaxTurns int
	// MaxDuration bounds wall-clock run time, checked at the turn boundary (never
	// mid-stream), so a run ends cleanly rather than being aborted in flight (0 = off).
	MaxDuration time.Duration
	// Settlement, when set with a Prompt, runs a bounded wrap-up phase when a budget
	// (MaxTurns/MaxDuration) is hit — injecting the prompt and hiding DisabledTools —
	// so a budget-terminated run checkpoints its findings. See harness.Settlement.
	Settlement     *harness.Settlement
	MaxTokens      int
	Temperature    *float64
	MaxConcurrency int
	WorkingDir     string

	// ToolOutputDir, when set, makes oversized tool output spill to a file there
	// (full content preserved) and the tool return a head + pointer instead of
	// discarding the overflow (tool.Capture). MaxToolOutputChars caps the head
	// size fed to the model (0 = default 30000).
	ToolOutputDir      string
	MaxToolOutputChars int

	// BashEnv holds extra "KEY=VALUE" entries injected into the environment of
	// Bash subprocesses (foreground + background), overriding inherited values.
	// The agent's own process env is untouched. Empty = inherit unchanged. Used
	// e.g. to route child-command HTTP through a proxy and trust its CA.
	BashEnv []string

	// Transcript, when non-nil, persists the conversation to an append-only
	// JSONL log so the session can be resumed (see Session.Resume). Subagents
	// write their own sidechain files under the same store.
	Transcript *transcript.Store
	// SessionID names the transcript file. Empty generates a fresh id (read it
	// back via Session.SessionID).
	SessionID string

	// TokenBudget, when > 0, lets the agent keep working (with budget nudges)
	// after it would otherwise stop, until ~90% of the output-token budget or
	// diminishing returns.
	TokenBudget int
	// EscalateMaxTokens retries a max_tokens truncation with a raised output cap
	// before falling back to resume-recovery.
	EscalateMaxTokens bool

	// DisableBackgroundTasks, when true, prevents the SDK from injecting the
	// background-task management tools (TaskOutput, TaskStop, TaskList, Monitor)
	// into this session's registry. Use for focused single-purpose agents (e.g.
	// goal decomposers, structured-output callers) that should only see the tools
	// explicitly provided in Options.Tools. The global AGENT_CORE_DISABLE_BACKGROUND_TASKS
	// env var disables them for every session; this field is the per-session equivalent.
	DisableBackgroundTasks bool

	// NonStreaming runs every model call as a single non-streaming request
	// (Provider.Complete) instead of a token stream. The host still receives the
	// same event sequence (text/thinking/tool_use/usage), just delivered when the
	// full response arrives rather than incrementally. Zero value = streaming.
	NonStreaming bool

	// Deps optionally overrides side-effect boundaries (testing/advanced use).
	Deps harness.QueryDeps
}

// PlanOptions configures plan mode.
type PlanOptions struct {
	// Approver decides whether a presented plan is accepted. Nil auto-approves.
	Approver plan.Approver
	// StartInPlanMode begins the session read-only (the agent must ExitPlanMode
	// to implement). If false, the agent enters plan mode itself via EnterPlanMode.
	StartInPlanMode bool
	// TargetMode is the permission mode after approval (default acceptEdits).
	TargetMode permission.Mode
}

// MemoryOptions configures long-term memory.
type MemoryOptions struct {
	Store *memory.Store
	// AutoInject prepends memories relevant to each prompt into the conversation.
	AutoInject bool
	// MaxInject caps auto-injected memories (default 3).
	MaxInject int
	// IncludeIndexInPrompt adds the memory index to the system prompt.
	IncludeIndexInPrompt bool
}

// Session is a long-lived conversation. Call Prompt repeatedly; state
// (messages, usage) persists across calls (FR-07.1/2). Not safe for concurrent
// Prompt calls on the same Session.
type Session struct {
	opts      Options
	registry  *tool.Registry
	compactor harness.Compactor
	planCtrl  *plan.Controller
	messages  []llm.Message
	usage     llm.Usage

	sessionID string
	store     *transcript.Store
	writer    *transcript.Writer
	tasks     *tool.Manager
	unlock    *tool.UnlockSet // deferred-tool call gate (nil when no deferred tools)
	// skippedRecords 是 Resume 因无法解析而丢弃的行数（F395）。
	// 经 SkippedRecords 暴露，让调用方能说「历史是**部分**的」而不是默默假装完整。
	skippedRecords int
}

// NewSession builds a Session, applying defaults.
func NewSession(opts Options) *Session {
	tools := opts.Tools
	if tools == nil {
		tools = tool.DefaultTools()
	}
	if opts.PermissionMode == "" {
		opts.PermissionMode = permission.ModeDefault
	}
	s := &Session{opts: opts}
	// Exactly one context manager. Compactor (host-supplied) wins over the
	// built-in Compaction: a session holds a single compactor, so the two can
	// never both run — which matters because they have incompatible contracts
	// (Compaction rewrites l.messages in place; a ContextView must not).
	if opts.Compactor != nil {
		if opts.Compaction != nil {
			s.warn("both Compactor and Compaction are set — Compaction is IGNORED. " +
				"They are mutually exclusive context managers; set only one.")
		}
		s.compactor = opts.Compactor
	} else if opts.Compaction != nil {
		s.compactor = compaction.New(*opts.Compaction, compaction.ProviderSummarizer(opts.Provider, opts.MaxTokens, opts.NonStreaming))
	}
	if opts.Plan != nil {
		start := opts.PermissionMode
		if opts.Plan.StartInPlanMode {
			start = permission.ModePlan
		}
		s.planCtrl = plan.NewController(start, opts.Plan.TargetMode)
		tools = append(tools, plan.Tools(s.planCtrl, opts.Plan.Approver)...)
	}
	if opts.Memory != nil && opts.Memory.Store != nil {
		tools = append(tools, memory.Tools(opts.Memory.Store)...)
	}
	if opts.Skills != nil {
		tools = append(tools, opts.Skills.Tool())
	}
	if opts.EnableWebFetch {
		tools = append(tools, tool.NewWebFetch(tool.WebFetchConfig{Proxy: opts.WebFetchProxy, CACert: opts.WebFetchCACert, InsecureTLS: opts.WebFetchInsecureTLS}))
	}
	if opts.EnableWebSearch {
		// A misconfigured backend (unknown name, or brave-free without a key)
		// drops the tool rather than failing the whole session — the rest of the
		// agent stays usable and the missing tool surfaces the misconfig.
		if ws, err := tool.NewWebSearch(tool.WebSearchConfig{Backend: opts.WebSearchBackend, BraveAPIKey: opts.BraveSearchAPIKey, TavilyAPIKey: opts.TavilySearchAPIKey, DeepSeekBaseURL: opts.DeepSeekSearchBaseURL, DeepSeekAPIKey: opts.DeepSeekSearchAPIKey, DeepSeekModel: opts.DeepSeekSearchModel, Proxy: opts.WebSearchProxy, CACert: opts.WebSearchCACert, InsecureTLS: opts.WebSearchInsecureTLS}); err == nil {
			tools = append(tools, ws)
		}
	}
	if opts.Todos != nil {
		tools = append(tools, opts.Todos.Tool())
	}
	if opts.AskUser != nil {
		tools = append(tools, tool.NewAskUserQuestion(opts.AskUser))
	}
	// A session id is always needed (it names the background-task temp dir, and
	// the transcript file when persistence is on).
	s.sessionID = opts.SessionID
	if s.sessionID == "" {
		s.sessionID = transcript.NewSessionID()
	}
	// Background task execution: a per-session manager plus the tools that read and
	// control it. Disabled by the global AGENT_CORE_DISABLE_BACKGROUND_TASKS env var
	// or by setting Options.DisableBackgroundTasks for this session only.
	if !tool.BackgroundTasksDisabled() && !opts.DisableBackgroundTasks {
		if mgr, err := tool.NewManager(s.sessionID); err == nil {
			s.tasks = mgr
			tools = append(tools, tool.NewTaskOutput(), tool.NewTaskStop(), tool.NewTaskList(), tool.NewMonitor())
		}
	}
	s.registry = tool.NewRegistry(tools...)
	// Deferred tools: withhold their schemas (harness filters by opts.DeferredTools)
	// but keep them callable via the two always-loaded access tools. Both close over
	// the registry (which already holds the deferred tools) and are added to it.
	if len(opts.DeferredTools) > 0 {
		s.unlock = opts.UnlockSet
		if s.unlock == nil {
			s.unlock = tool.NewUnlockSet(opts.DeferredTools...)
		}
		s.registry.Add(tool.NewSearchExtraTools(s.registry, opts.DeferredTools))
		s.registry.Add(tool.NewExecuteExtraTool(s.registry, s.unlock))
	}
	if opts.Transcript != nil {
		s.store = opts.Transcript
		s.writer = s.store.NewWriter(s.sessionID, "")
	}
	return s
}

// Close releases session resources, killing any background tasks and removing
// their temporary output directory. Safe to call multiple times. Hosts running a
// long-lived Session should defer Close; Run does so automatically.
//
// Close also reports a transcript that stopped recording: the Writer retains its
// append error so the agent loop never dies on a full disk, and this is where
// the host learns the audit trail is incomplete. Callers should not discard the
// error — it means audit records from this session were dropped.
func (s *Session) Close() error {
	if s.tasks != nil {
		s.tasks.Cleanup()
		s.tasks = nil
	}
	if s.writer != nil {
		if err := s.writer.Err(); err != nil {
			return fmt.Errorf("agentcore: transcript for session %s is incomplete — records were dropped: %w", s.sessionID, err)
		}
	}
	return nil
}

// Messages returns the conversation history.
func (s *Session) Messages() []llm.Message { return s.messages }

// Usage returns cumulative token usage.
func (s *Session) Usage() llm.Usage { return s.usage }

// Reset clears the conversation.
func (s *Session) Reset() { s.messages = nil; s.usage = llm.Usage{} }

// SessionID returns the transcript session id (empty if persistence is off).
func (s *Session) SessionID() string { return s.sessionID }

// UnlockSet returns the session's deferred-tool call gate (nil when no deferred
// tools). Hosts Add() to it to unlock skill-gated tools at runtime.
func (s *Session) UnlockSet() *tool.UnlockSet { return s.unlock }

// Resume reloads a prior conversation from the transcript store, rebuilding the
// message history and cumulative usage so the next Prompt continues it. Requires
// Options.Transcript to be set. Subsequent messages append to the same file.
func (s *Session) Resume(sessionID string) error {
	if s.store == nil {
		return errors.New("agentcore: Resume requires Options.Transcript")
	}
	// F395 · 坏行不再让整段历史丢失（见 transcript.LoadTolerant）。计数记在 session 上，
	// 让上层能说出来而不是假装历史完整。
	recs, skipped, err := s.store.LoadTolerant(s.store.MainPath(sessionID))
	if err != nil {
		return err
	}
	if skipped > 0 {
		log.Printf("[transcript] 会话 %s 有 %d 行损坏已跳过，其余 %d 条记录照常恢复（F395）",
			sessionID, skipped, len(recs))
	}
	s.skippedRecords = skipped
	msgs, usage := transcript.Messages(recs)
	s.messages = cleanResumed(msgs)
	s.usage = usage
	s.sessionID = sessionID
	s.writer = s.store.ResumeWriter(sessionID, transcript.LastUUID(recs))
	return nil
}

// SkippedRecords reports how many transcript lines Resume had to discard as
// unparseable (F395). 0 means the history was restored completely.
func (s *Session) SkippedRecords() int { return s.skippedRecords }

// cleanResumed drops assistant tool calls whose results were never persisted —
// a crash mid-tool would otherwise leave a dangling tool_use that the API
// rejects.
//
// F398 · 这条原来只处理**末尾**悬空（`for len(msgs) > 0 { last := ... }`）。
// 那对「崩溃发生在最后一条」是对的，但对「中途丢了一条」不够 —— 而后者正是
// 损坏 transcript 的常态形态。
//
// 生产实证（transcript 探针，`zz_probe8_test.go`）：把一条 tool_result 行换成
// 100 字节 NUL 后，`LoadTolerant` 跳过它、其余照常加载，结果留下
// `dangling_mid_file=1` —— 一个**中间**的 tool_use 没有对应 result。
// Anthropic/OpenAI 的 API 对这种请求返回 400，于是 Resume 之后的第一轮直接失败。
//
// 生产文件 `exp14-main` 恰好躲过了：坏行落在 user→assistant 边界，不涉及工具。
// 但那是运气，不是结构保证。任何落在 tool_use/tool_result 之间的坏行都会触发。
//
// 修法：不只看末尾，而是**全局**扫描，两个方向都处理。这是幂等的：干净的
// 历史原样返回。
//
// R397 Q5 · 必须**双向对称**。F398 原来只收 tool_result 去反摘 tool_use，
// 反过来（坏行落在 tool_use 行上 ⇒ 剩孤立 tool_result）完全没处理：
//
//	OpenAI : "tool message must be a response to a preceding tool_calls"
//	Anthropic: "unexpected tool_use_id"
//
// 两边都 400。F398 把一个 400 换成了另一个 400 —— 只修了一半。
//
// R397 Q4 · 「整条变空就删」会让**相邻两条 user 消息相连**。Anthropic 要求
// 角色交替，连着两条 user 也 400。所以删完还要合并相邻同角色消息。
func cleanResumed(msgs []llm.Message) []llm.Message {
	// 收集两个方向的 id。
	answered := make(map[string]bool) // tool_use 的 ID → 有 result
	declared := make(map[string]bool) // tool_result 的 ToolUseID → 有 tool_use
	for _, m := range msgs {
		for _, b := range m.Content {
			switch b.Type {
			case llm.BlockToolResult:
				answered[b.ToolUseID] = true
			case llm.BlockToolUse:
				declared[b.ID] = true
			}
		}
	}

	// 任一方向有孤儿才走重建，让干净历史零分配。
	orphan := false
	for _, m := range msgs {
		for _, b := range m.Content {
			switch b.Type {
			case llm.BlockToolUse:
				if !answered[b.ID] {
					orphan = true
				}
			case llm.BlockToolResult:
				if !declared[b.ToolUseID] {
					orphan = true
				}
			}
		}
	}
	if orphan {
		kept := make([]llm.Message, 0, len(msgs))
		for _, m := range msgs {
			blocks := make([]llm.ContentBlock, 0, len(m.Content))
			for _, b := range m.Content {
				switch b.Type {
				case llm.BlockToolUse:
					if !answered[b.ID] {
						continue // 没有 result 的发起
					}
				case llm.BlockToolResult:
					if !declared[b.ToolUseID] {
						continue // 没有发起的孤立结果
					}
				}
				blocks = append(blocks, b)
			}
			if len(blocks) == 0 {
				continue // 整条都是孤儿，消息本身也失去意义
			}
			m.Content = blocks

			// 合并相邻同角色消息：删掉一条 assistant 后，两条 user 可能相连。
			//
			// R399 · 但**边界标记必须保持独立**。压缩后的历史本身就是
			// `boundary(user) + summary(user)` 两条相邻 user（compaction.go 的
			// `out = append(out, boundary, summaryMsg)`，transcript 按消息写盘）。
			// 一旦本次清理命中 orphan（正是本修复针对的损坏场景），这两条就会被
			// 合并成「一条两块的消息」⇒ `llm.IsBoundaryMarker` 要求 `len(Content)==1`，
			// 合并后返回 false ⇒ `MessagesForAPI` 不再从边界切分 ⇒ Resume 后把
			// **边界之前的原始历史**重新发给模型（上下文爆掉/触发重复压缩）。
			//
			// 同时 compact_boundary 块在 anthropic 适配器里没有对应 case，会被静默
			// 丢弃，边界元数据一并丢失。
			if n := len(kept); n > 0 && kept[n-1].Role == m.Role &&
				!llm.IsBoundaryMarker(kept[n-1]) && !llm.IsBoundaryMarker(m) {
				kept[n-1].Content = append(kept[n-1].Content, m.Content...)
				continue
			}
			kept = append(kept, m)
		}
		msgs = kept
	}

	// 仍然保留末尾裁剪：摘掉悬空 tool_use 之后，末尾可能留下一条空的
	// assistant 消息（例如它本来只有 tool_use），以及后续的收尾逻辑。
	for len(msgs) > 0 {
		last := msgs[len(msgs)-1]
		if last.Role == llm.RoleAssistant && len(last.ToolUses()) > 0 {
			msgs = msgs[:len(msgs)-1]
			continue
		}
		break
	}
	return msgs
}

// buildSystemReminder assembles the <system-reminder> content. Today's date is
// always included; extra is appended when non-empty.
func buildSystemReminder(extra string) string {
	date := time.Now().Format("2006-01-02")
	var b strings.Builder
	b.WriteString("<system-reminder>\n# currentDate\nToday's date is ")
	b.WriteString(date)
	b.WriteString(".")
	if extra != "" {
		b.WriteString("\n")
		b.WriteString(extra)
	}
	b.WriteString("\n</system-reminder>")
	return b.String()
}

// warn reports a configuration warning to the host, if it asked for them.
func (s *Session) warn(msg string) {
	if s.opts.OnWarn != nil {
		s.opts.OnWarn("agentcore: " + msg)
	}
}

func (s *Session) system() []string {
	out := append([]string(nil), s.opts.SystemPrompt...)
	out = append(out, s.opts.AppendSystemPrompt...)
	if s.opts.Memory != nil && s.opts.Memory.Store != nil && s.opts.Memory.IncludeIndexInPrompt {
		out = append(out, s.opts.Memory.Store.SystemSegment())
	}
	return out
}

// hookFirer is the optional host-fired subset of the hook system.
type hookFirer interface {
	FireSessionStart(context.Context)
	FireUserPromptSubmit(context.Context, string) string
}

// Prompt appends a user message and streams the agent loop to completion. The
// final event is KindResult; Session state is updated when the consumer reaches
// it (FR-07.3).
func (s *Session) Prompt(ctx context.Context, input string) iter.Seq2[harness.Event, error] {
	// Auto-inject memories relevant to this prompt (Phase 4).
	if s.opts.Memory != nil && s.opts.Memory.AutoInject && s.opts.Memory.Store != nil {
		max := s.opts.Memory.MaxInject
		if max <= 0 {
			max = 3
		}
		if mems := s.opts.Memory.Store.Relevant(input, max); len(mems) > 0 {
			input = input + "\n\n" + memory.RenderForInjection(mems, time.Now())
		}
	}

	// UserPromptSubmit hooks may inject additional context (FR-08.2).
	if hf, ok := s.opts.Hooks.(hookFirer); ok {
		if len(s.messages) == 0 {
			hf.FireSessionStart(ctx)
		}
		if extra := hf.FireUserPromptSubmit(ctx, input); extra != "" {
			input = input + "\n\n" + extra
		}
	}
	// Surface any background-task completions that landed since the previous turn
	// returned, before the new user message.
	if s.tasks != nil {
		if notes := s.tasks.DrainNotifications(); len(notes) > 0 {
			var b strings.Builder
			for i, n := range notes {
				if i > 0 {
					b.WriteString("\n")
				}
				b.WriteString(n.String())
			}
			nm := llm.UserText(b.String())
			s.messages = append(s.messages, nm)
			if s.writer != nil {
				s.writer.RecordMessage(nm, llm.Usage{})
			}
		}
	}
	userMsg := llm.UserText(input)
	s.messages = append(s.messages, userMsg)
	if s.writer != nil {
		s.writer.RecordMessage(userMsg, llm.Usage{})
		ctx = transcript.WithSessionID(ctx, s.sessionID)
	}
	var reminderExtra string
	if s.opts.SystemReminderFunc != nil {
		reminderExtra = s.opts.SystemReminderFunc()
	}
	in := harness.QueryInput{
		Provider:           s.opts.Provider,
		System:             s.system(),
		DynamicBoundary:    s.opts.DynamicBoundary,
		Messages:           s.messages,
		SystemReminder:     buildSystemReminder(reminderExtra),
		Tools:              s.registry,
		DeferredTools:      s.opts.DeferredTools,
		MaxTokens:          s.opts.MaxTokens,
		Temperature:        s.opts.Temperature,
		MaxTurns:           s.opts.MaxTurns,
		MaxDuration:        s.opts.MaxDuration,
		Settlement:         s.opts.Settlement,
		MaxConcurrency:     s.opts.MaxConcurrency,
		WorkingDir:         s.opts.WorkingDir,
		Todos:              s.opts.Todos,
		ToolOutputDir:      s.opts.ToolOutputDir,
		MaxToolOutputChars: s.opts.MaxToolOutputChars,
		Tasks:              s.tasks,
		BashEnv:            s.opts.BashEnv,
		PermissionMode:     s.opts.PermissionMode,
		Allowed:            s.opts.AllowedTools,
		Disallowed:         s.opts.DisallowedTools,
		CanUseTool:         s.opts.CanUseTool,
		Hooks:              s.opts.Hooks,
		Compactor:          s.compactor,
		TokenBudget:        s.opts.TokenBudget,
		EscalateMaxTokens:  s.opts.EscalateMaxTokens,
		NonStreaming:       s.opts.NonStreaming,
	}
	if s.writer != nil {
		in.Recorder = s.writer
	}
	if s.planCtrl != nil {
		in.PermissionModeFunc = s.planCtrl.Mode
	}
	inner := harness.Query(ctx, in, s.opts.Deps)
	return func(yield func(harness.Event, error) bool) {
		for ev, err := range inner {
			if ev.Kind == harness.KindResult && ev.Terminal != nil {
				s.messages = ev.Terminal.Messages
				s.usage = ev.Terminal.Usage
			}
			if !yield(ev, err) {
				return
			}
		}
	}
}

// Run is a one-shot convenience: it creates a Session, runs a single prompt to
// completion, and returns the assistant's final text (FR-07.4).
func Run(ctx context.Context, opts Options, input string) (string, error) {
	s := NewSession(opts)
	defer s.Close()
	var text string
	var rerr error
	for ev, err := range s.Prompt(ctx, input) {
		if err != nil {
			return "", err
		}
		if ev.Kind == harness.KindResult && ev.Terminal != nil {
			text = ev.Terminal.Text
			if ev.Terminal.Err != nil {
				rerr = ev.Terminal.Err
			}
		}
	}
	return text, rerr
}
