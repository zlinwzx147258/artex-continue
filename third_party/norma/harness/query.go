package harness

import (
	"context"
	"fmt"
	"iter"
	"log"
	"runtime/debug"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

// QueryInput is a fully-resolved request to run the loop.
type QueryInput struct {
	Provider        llm.Provider
	System          []string
	DynamicBoundary int
	Messages        []llm.Message // conversation including the latest user turn
	// SystemReminder, when non-empty, is prepended as the first message on each
	// model call. It is not stored in conversation history — the host builds it
	// fresh per Prompt call so it never accumulates across turns.
	SystemReminder string
	Tools          *tool.Registry
	// DeferredTools names tools whose schemas are withheld from the model's tool
	// list (they stay in Tools and are invoked via ExecuteExtraTool). Empty = all
	// tool schemas sent as usual.
	DeferredTools []string
	MaxTokens     int
	Temperature   *float64
	// MaxTurns bounds tool-turns (0 = off). MaxDuration bounds wall-clock time,
	// checked at the turn boundary so a turn is never aborted mid-stream — unlike
	// cancelling ctx, which cuts an in-flight stream/tool (0 = off).
	MaxTurns       int
	MaxDuration    time.Duration
	MaxConcurrency int
	// NonStreaming makes each model call a single non-streaming request (via
	// QueryDeps.CallModelSync / Provider.Complete) instead of a token stream. The
	// loop still emits the same KindText/KindThinking/KindToolUse/KindUsage events
	// to the host — they are surfaced once, when the full response arrives, rather
	// than incrementally. Zero value = streaming (unchanged default).
	NonStreaming bool
	WorkingDir   string
	AgentID      string
	// ToolOutputDir, when set, makes oversized tool output spill to a file there
	// (full content kept) instead of being discarded; MaxToolOutputChars sets the
	// per-tool output budget (head size; 0 = default 30000). See tool.Capture.
	ToolOutputDir      string
	MaxToolOutputChars int

	// Tasks, when non-nil, is the background-task manager shared with the tools.
	// The loop drains its completion notifications into the conversation between
	// tool turns so the model learns when background work finishes.
	Tasks *tool.Manager

	// Todos, when non-nil, enables todo system-reminders: when the model hasn't
	// used TodoWrite for TodoReminderTurnsSinceWrite turns (and it's been at least
	// TodoReminderTurnsBetweenReminder turns since the last reminder), the current
	// list is re-surfaced as a <system-reminder> user message. Throttle turns are
	// derived by scanning the API-visible history, so it survives compaction and
	// resume. 0 thresholds default to 10/10 (mirrors claude-code).
	Todos                            *tool.TodoStore
	TodoReminderTurnsSinceWrite      int
	TodoReminderTurnsBetweenReminder int

	// BashEnv holds extra "KEY=VALUE" entries injected into Bash subprocess
	// environments (foreground + background). Empty = inherit unchanged.
	BashEnv []string

	// Permission policy.
	PermissionMode     permission.Mode
	PermissionModeFunc func() permission.Mode
	Allowed            []string
	Disallowed         []string
	CanUseTool         permission.CanUseTool

	// Hooks is optional lifecycle instrumentation. Nil disables it.
	Hooks HookRunner
	// Compactor is optional context-window management. Nil disables it.
	Compactor Compactor
	// Recorder, when non-nil, is notified as the conversation grows so a host can
	// persist a transcript. It fires for genuinely new messages (births) in
	// order, and for compaction boundaries; it is never called for compaction's
	// ephemeral working-set edits (MicroCompact tool-result clearing), so the
	// recorded transcript is the raw, full-fidelity history.
	Recorder Recorder

	// TokenBudget, when > 0, enables budget-driven continuation: after a turn
	// with no tool calls, the agent is nudged to keep working until ~90% of the
	// budget (output tokens), stopping early on diminishing returns.
	TokenBudget int
	// EscalateMaxTokens, when true, first retries a max_tokens truncation with a
	// raised output cap (64k) before falling back to resume-recovery.
	EscalateMaxTokens bool

	// Settlement, when non-nil with a Prompt, runs a bounded wrap-up phase the
	// moment a budget (MaxTurns/MaxDuration) is hit: it injects Prompt as a user
	// turn and hides DisabledTools, so a budget-terminated run can checkpoint its
	// findings instead of ending abruptly. The run still finishes with the budget's
	// reason (ReasonMaxTurns/ReasonTimeout), never ReasonCompleted. Nil = off.
	Settlement *Settlement
}

// Settlement configures the wrap-up phase that runs when a budget is hit.
type Settlement struct {
	Prompt        string   // wrap-up instruction injected as a user turn (empty = settlement off)
	MaxTurns      int      // turn budget for the wrap-up phase itself (0 = default 2)
	DisabledTools []string // tool names hidden from the model during wrap-up (e.g. ["Bash"])
	// GraceBudget is the wrap-up phase's wall-clock budget for TOOL execution
	// (0 = defaultSettleGrace). MaxTurns alone cannot bound the phase: settleTurn
	// only advances after a tool call RETURNS, so a settlement tool that never
	// returns pins the run forever and the loop's maxLoopIterations backstop (which
	// is checked between iterations) is never reached. This budget is deliberately
	// NOT the run's MaxDuration — that deadline has already fired when wrap-up
	// begins — but a fresh, wrap-up-scoped grace, so the phase always ends.
	GraceBudget time.Duration
	// WritebackTools names the tools the caller considers mandatory write-backs of
	// the wrap-up phase (e.g. report_finding / insert_assets / record_fact for a
	// worker). It exists only to make ONE decision: whether a wrap-up turn that ends
	// in PROSE (no tool call) should get a single nudge instead of ending the whole
	// run on the spot (F243 / R277 — see the prose branch in run()).
	// Empty = off: prose still ends the run immediately, exactly as before, which is
	// what a settlement whose only desired ending IS prose (mainagent) wants.
	WritebackTools []string
	// PromptByReason optionally overrides Prompt based on WHY the run settled
	// (keyed by the terminal reason, e.g. ReasonTimeout / ReasonMaxTurns). When the
	// settling reason has a non-empty entry here it is used; otherwise Prompt is used.
	// Lets a caller inject a different wrap-up depending on whether a run was cut by
	// its time budget vs its step budget, without knowing which at build time.
	PromptByReason map[TerminalReason]string
}

// maxSettleProseNudges is the hard cap on wrap-up prose nudges (F243 / R277).
// One is enough to carry a model past the item it just answered in prose; more
// would let a model that never calls a tool consume the whole wrap-up grace in
// model rounds, trading "lost write-backs" for "lost write-backs plus a longer
// pin". This constant is what makes the guard terminate by construction: the
// nudge branch can fire at most maxSettleProseNudges times per run.
const maxSettleProseNudges = 1

// shouldProseNudge reports whether a wrap-up turn that ended in prose should get
// the single F243 nudge instead of finishing.
//
// Every condition is a reason to stay out of the way:
//   - no writeback tools declared → the caller wants prose to end the phase (this
//     is also the default for every existing caller, so their behavior is
//     unchanged);
//   - a writeback already executed this phase → the checkpoint is progressing;
//   - the nudge budget is spent → at most one, ever;
//   - the wrap-up grace has expired → the next round's tools would be refused on
//     arrival as "tool execution interrupted", so nudging would only burn a model
//     round and truncate the checkpoint (same call as settleToolsExpired).
func (l *loop) shouldProseNudge() bool {
	s := l.in.Settlement
	if s == nil || len(s.WritebackTools) == 0 {
		return false
	}
	if l.settleWroteBack {
		return false
	}
	if l.settleProseNudges >= maxSettleProseNudges {
		return false
	}
	return !l.settleToolsExpired()
}

// settleProseNudgeText builds the F243 nudge. It is deliberately conditional
// ("if you still have … write it back; otherwise confirm and stop") because the
// harness CANNOT tell "the model finished" from "the model forgot" — asserting
// that work is missing would push the model to invent it. The writeback names come
// from the caller's Settlement.WritebackTools so the nudge stays in sync with the
// prompt it is completing, not a second hardcoded list.
func (l *loop) settleProseNudgeText() string {
	names := "（未声明）"
	if s := l.in.Settlement; s != nil && len(s.WritebackTools) > 0 {
		names = strings.Join(s.WritebackTools, " / ")
	}
	return "⛔ 收尾阶段还没有成功执行任何一次写回就收到了纯文本回复 —— 这会让本轮的收尾结果整个作废。" +
		"请【先】用工具把还没写回的内容落库（可用工具：" + names + "；漏洞判定为 0 是合法结论，不需要为它编造 finding）。" +
		"如果你确认所有该写回的内容都已写完，请直接回复一句总结、不要调用任何工具，本轮就此结束。"
}

// markSettleWritebacks records whether this wrap-up turn executed any of the
// caller's declared writeback tools, so a later prose turn knows whether the
// checkpoint is already progressing. Only successful (non-error) results count: a
// writeback refused as "tool execution interrupted" is exactly the failure F243 is
// about, so counting it would disable the guard in the case it exists for.
func (l *loop) markSettleWritebacks(results, toolUses []llm.ContentBlock) {
	s := l.in.Settlement
	if s == nil || len(s.WritebackTools) == 0 || l.settleWroteBack {
		return
	}
	want := make(map[string]bool, len(s.WritebackTools))
	for _, n := range s.WritebackTools {
		want[n] = true
	}
	ok := make(map[string]bool, len(results))
	for _, r := range results {
		if r.Type == llm.BlockToolResult && !r.IsError {
			ok[r.ToolUseID] = true
		}
	}
	for _, u := range toolUses {
		if u.Type == llm.BlockToolUse && want[u.Name] && ok[u.ID] {
			l.settleWroteBack = true
			return
		}
	}
}

// promptFor returns the wrap-up prompt to inject for a settling reason: the
// PromptByReason override when present and non-empty, else the base Prompt.
func (s *Settlement) promptFor(reason TerminalReason) string {
	if s.PromptByReason != nil {
		if p := s.PromptByReason[reason]; p != "" {
			return p
		}
	}
	return s.Prompt
}

// Compactor is the harness's view of the compaction system (implemented in
// package compaction). Compaction is non-destructive; the harness sends only
// llm.MessagesForAPI(messages) to the model.
type Compactor interface {
	// Pre conditions the history before a model request. lastInputTokens is the
	// total token size the previous model response reported (0 if none yet), used
	// as the initial gate count in preference to local estimation.
	Pre(ctx context.Context, msgs []llm.Message, lastInputTokens int) []llm.Message
	Reactive(ctx context.Context, msgs []llm.Message) ([]llm.Message, bool)
	IsOverflow(err error) bool
}

// ContextView is optionally implemented by a Compactor that builds the request
// message array itself, replacing llm.MessagesForAPI. Hosts with their own
// context manager (e.g. model-driven compression) implement it to project the
// history per request without mutating it.
//
// View MUST be pure: the returned slice is used for this request only and is
// never written back to the loop's history. Implementations that depend on
// stable message identity (content hashing, per-message refs) rely on this —
// writing back would change message bytes and invalidate that identity.
type ContextView interface {
	View(ctx context.Context, msgs []llm.Message) []llm.Message
}

// summaryPrefixSetter is optionally implemented by compaction.Compactor so
// AutoCompact's summarization call can fork the parent session's System,
// DynamicBoundary, Tools, and SystemReminder prefix instead of starting cold (F405).
type summaryPrefixSetter interface {
	SetSummaryPrefix(system []string, dynamicBoundary int, tools []llm.ToolSchema, systemReminder string)
}

// apiCallRecorder is optionally implemented by compaction.Compactor to track
// when the previous model API response completed for MicroCompact's cache-idle
// gate (F405).
type apiCallRecorder interface {
	RecordAPICall(at time.Time)
}

// Recorder receives conversation events for durable transcript persistence
// (implemented in package transcript). RecordMessage fires once per new message
// in birth order; usage carries the token delta attributed to that turn
// (assistant messages only; zero otherwise). RecordBoundary fires when
// compaction inserts a boundary, for observability — boundaries are not part of
// the raw reconstructable history.
type Recorder interface {
	RecordMessage(m llm.Message, usage llm.Usage)
	RecordBoundary(meta llm.BoundaryMeta)
}

// HookRunner is the harness's view of the hook system (implemented in package
// hook). Stop returns two distinct outcomes: preventContinuation (hard
// terminate) and/or blockingErrors (inject + continue).
type HookRunner interface {
	PreToolUse(ctx context.Context, name string, input []byte) (block bool, message string, updated []byte)
	PostToolUse(ctx context.Context, name string, input, result []byte, isErr bool)
	Stop(ctx context.Context, messages []llm.Message) (prevent bool, blockingErrors []string, message string)
}

// QueryDeps are injectable side-effect boundaries for testing (FR-01.6).
type QueryDeps struct {
	CallModel func(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error]
	// CallModelSync is the non-streaming counterpart of CallModel, used when
	// QueryInput.NonStreaming is set. It performs a single request and returns the
	// fully assembled assistant message, the stop reason, and cumulative usage.
	CallModelSync func(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error)
	NewID         func() string
}

func (d *QueryDeps) withDefaults(in QueryInput) {
	if d.CallModel == nil && in.Provider != nil {
		d.CallModel = in.Provider.Stream
	}
	if d.CallModelSync == nil && in.Provider != nil {
		d.CallModelSync = in.Provider.Complete
	}
	if d.NewID == nil {
		var n int64
		d.NewID = func() string { return "id_" + strconv.FormatInt(atomic.AddInt64(&n, 1), 10) }
	}
}

// Query runs the agent loop and returns its event stream. The final event is
// always KindResult carrying a Terminal (unless the consumer stops early).
//
// R101: "the final event is always KindResult" is enforced here, not assumed.
// The iterator body runs on the CONSUMER's goroutine (the range-over-func
// caller), and the consumer is frequently a self-started host goroutine — the
// AR-TEX fork's plannerLoop/workerLoop, for instance — whose stack has no
// recover above it. A panic escaping l.run() therefore does not just end this
// run: Go maps an unrecovered panic in ANY goroutine to a process-fatal error,
// so one bad tool/compactor/hook callback would take down every concurrent task
// in the process. Guarding here keeps the blast radius at "this run" and, unlike
// crashing, leaves the host with a diagnosable terminal state.
//
// The panic is converted into an ordinary ReasonModelError terminal (a reason the
// host already classifies) whose Err carries the panic value, with the full stack
// logged. The message is deliberately honest about the origin: it names the panic
// and says the stack is in the log rather than pretending a provider call failed.
func Query(ctx context.Context, in QueryInput, deps QueryDeps) iter.Seq2[Event, error] {
	deps.withDefaults(in)
	conc := in.MaxConcurrency
	if conc <= 0 {
		conc = 10
	}
	return func(yield func(Event, error) bool) {
		l := &loop{ctx: ctx, in: in, deps: deps, yield: yield, sem: make(chan struct{}, conc)}
		l.messages = append([]llm.Message(nil), in.Messages...)
		defer func() {
			if r := recover(); r != nil {
				// A panic raised by the CONSUMER's loop body arrives here too, and it
				// must be re-panicked unchanged: the iterator function may not swallow
				// it (the runtime turns that into
				// "range function recovered a loop body panic and did not resume
				// panicking", destroying the original value and stack). Only a panic
				// from the loop itself is ours to convert. See loop.inYield.
				if l.inYield {
					panic(r)
				}
				stack := debug.Stack()
				log.Printf("[harness] run panic: %v\n%s", r, stack)
				// Report through the loop's own yield so the consumer sees a normal
				// terminal event, unless the consumer already stopped (NC-06: calling
				// yield after it returned false panics Go's iter.Seq2 runtime).
				if l.stopped {
					return
				}
				l.inYield = true
				if !l.yield(Event{Kind: KindResult, Terminal: &Terminal{
					Reason:   ReasonModelError,
					Err:      fmt.Errorf("norma: 运行内部错误(panic): %v", r),
					Usage:    l.usage,
					Turns:    l.turnCount,
					Messages: l.messages,
				}}, nil) {
					l.stopped = true
				}
				l.inYield = false
			}
		}()
		l.run()
	}
}

// budgetTracker tracks token-budget continuation state.
type budgetTracker struct {
	continuationCount    int
	lastGlobalTurnTokens int
	lastDeltaTokens      int
}

type loop struct {
	ctx context.Context
	// toolCtx bounds tool execution with the run's MaxDuration deadline, so a tool
	// that overruns the wall-clock budget is interrupted mid-flight (the model call
	// stays on ctx — streams are never cut mid-flight). Derived from ctx, so a parent
	// cancellation (pause/kill/shutdown) still cancels it. Swapped to ctx once the
	// wrap-up phase begins, it carries a fresh wrap-up-scoped grace (see
	// boundSettleTools) so the phase is bounded in wall-clock terms too, not just by
	// settleMaxTurns (which a hung settlement tool never advances).
	toolCtx context.Context
	// stopSettleTool releases the wrap-up grace context handed to tools; nil until
	// the wrap-up phase begins.
	stopSettleTool context.CancelFunc
	// stopTool releases the MaxDuration deadline ctx set up in run(); nil when the
	// run has no wall-clock budget (toolCtx then aliases ctx). Kept so a bail-out on
	// a model-stream error can stop already-started tools at the same boundary
	// finish() uses (see drainAbandonedExec), without cancelling the parent ctx.
	stopTool context.CancelFunc
	in       QueryInput
	deps     QueryDeps
	yield    func(Event, error) bool
	sem      chan struct{} // bounds concurrent tool execution

	// inYield is true exactly while l.yield is on the stack, i.e. while the
	// CONSUMER's loop body is running. Go requires a range-over-func iterator
	// function to re-panic a panic raised by the loop body (the runtime reports
	// "range function recovered a loop body panic and did not resume panicking"),
	// and the two cases are indistinguishable by value alone: both arrive here as
	// a recovered panic. This flag is what separates "the consumer's body panicked"
	// (re-panic — not ours to swallow) from "the loop itself panicked" (convert to a
	// terminal event). See the panic barrier in Query.
	inYield bool
	// stopped is set the first time l.yield returns false. Once true, no
	// subsequent emit, finish, or panic-recovery path may call l.yield again
	// (Go's iter.Seq2 panics on double-yield after false, NC-06).
	stopped bool

	messages        []llm.Message
	usage           llm.Usage
	lastInputTokens int // total token size the previous model response reported (compaction gate)
	turnCount       int
	boundaryCount   int       // boundary markers already seen, so Recorder fires once each
	startTime       time.Time // loop start, for MaxDuration (wall-clock budget)

	// settlement (wrap-up) phase state, entered when a budget is hit
	settling     bool
	settleReason TerminalReason // the budget reason to finish with after wrap-up
	settleTurn   int
	// F243 (R277): a wrap-up turn that ends in prose ends the WHOLE run, so every
	// settlement step after the one the model just answered is lost.
	// settleWroteBack records whether this wrap-up phase has executed at least one
	// caller-declared writeback; when it has not, one prose-nudge round is granted.
	// settleProseNudges counts the nudges given (capped at maxSettleProseNudges).
	settleWroteBack   bool
	settleProseNudges int
	// F241 (R269): observability for the wrap-up window, which had NO log at all
	// (b20/b21/b22 carry zero settle/settleGrace lines, so the R269 mismatch could
	// only be inferred from writeback counts). settleStart is when the grace clock
	// began; settleGraceUsed is the budget actually granted after the caller's
	// GraceBudget resolution, so "window left" can be reported per round.
	settleStart     time.Time
	settleGraceUsed time.Duration

	// recovery / continuation state
	maxOutputTokensOverride      int
	maxOutputTokensRecoveryCount int
	hasAttemptedReactiveCompact  bool
	stopHookActive               bool
	budget                       budgetTracker
	lastContinue                 ContinueReason
}

const (
	budgetCompletionThresholdNum = 9 // 0.9
	budgetCompletionThresholdDen = 10
	budgetDiminishingThreshold   = 500
	escalatedMaxTokens           = 64000
	maxOutputTokensRecoveryLimit = 3
	// maxLoopIterations is a defensive backstop; turnCount counts only tool-turns,
	// so this only guards against a pathological recovery/continuation loop.
	maxLoopIterations = 10000
)

func (l *loop) emit(ev Event) bool {
	if l.stopped {
		return false
	}
	// Mark that the consumer's loop body is on the stack: a panic unwinding from
	// here must be re-panicked by Query's barrier, not converted. See loop.inYield.
	l.inYield = true
	ok := l.yield(ev, nil)
	l.inYield = false
	if !ok {
		l.stopped = true
	}
	return ok
}

// record forwards a newly appended message to the transcript Recorder, if any.
func (l *loop) record(m llm.Message, u llm.Usage) {
	if l.in.Recorder != nil {
		l.in.Recorder.RecordMessage(m, u)
	}
}

// injectTaskNotifications drains completion notifications from the background-task
// manager and appends them to the conversation as a user message, so the model is
// told when background work finishes. Returns true if any were injected.
func (l *loop) injectTaskNotifications() bool {
	if l.in.Tasks == nil {
		return false
	}
	notes := l.in.Tasks.DrainNotifications()
	if len(notes) == 0 {
		return false
	}
	var b strings.Builder
	for i, n := range notes {
		if i > 0 {
			b.WriteString("\n")
		}
		b.WriteString(n.String())
	}
	msg := llm.HarnessUserText(b.String())
	l.messages = append(l.messages, msg)
	l.record(msg, llm.Usage{})
	return true
}

// recordNewBoundary persists a boundary that compaction just inserted (detected
// by a rise in the boundary-marker count). It writes the post-boundary working
// set — the boundary marker, the summary, and the kept recent tail — as durable
// messages, so a COLD-START Resume restores the compacted view via MessagesForAPI
// instead of replaying raw history and re-summarizing. The tail is re-recorded
// after the boundary (it also exists earlier as births); only the post-boundary
// copy is sent to the model. RecordBoundary keeps the observability-only marker
// (a Type:"boundary" record, skipped during reconstruction).
func (l *loop) recordNewBoundary() {
	if l.in.Recorder == nil {
		return
	}
	c := countBoundaries(l.messages)
	if c <= l.boundaryCount {
		return
	}
	if i := llm.LastBoundaryIndex(l.messages); i >= 0 {
		if meta, ok := llm.ParseBoundaryMeta(l.messages[i]); ok {
			l.in.Recorder.RecordBoundary(meta)
		}
		for _, m := range l.messages[i:] { // boundary marker + summary + kept tail
			l.in.Recorder.RecordMessage(m, llm.Usage{})
		}
	}
	l.boundaryCount = c
}

func usageDelta(before, after llm.Usage) llm.Usage {
	return llm.Usage{
		InputTokens:      after.InputTokens - before.InputTokens,
		OutputTokens:     after.OutputTokens - before.OutputTokens,
		CacheReadTokens:  after.CacheReadTokens - before.CacheReadTokens,
		CacheWriteTokens: after.CacheWriteTokens - before.CacheWriteTokens,
	}
}

func countBoundaries(msgs []llm.Message) int {
	n := 0
	for _, m := range msgs {
		if llm.IsBoundaryMarker(m) {
			n++
		}
	}
	return n
}

func (l *loop) finish(reason TerminalReason, err error, text string) {
	l.stopSettleTools() // release the wrap-up grace timer; the loop is done
	if l.stopped {
		return
	}
	// The consumer's loop body runs inside this yield; mark it so a panic from the
	// body is re-panicked rather than converted (see loop.inYield / Query).
	l.inYield = true
	if !l.yield(Event{Kind: KindResult, Terminal: &Terminal{
		Reason:   reason,
		Err:      err,
		Usage:    l.usage,
		Turns:    l.turnCount,
		Messages: l.messages,
		Text:     text,
	}}, nil) {
		l.stopped = true
	}
	l.inYield = false
}

func (l *loop) maxTokens() int {
	if l.maxOutputTokensOverride > 0 {
		return l.maxOutputTokensOverride
	}
	if l.in.MaxTokens > 0 {
		return l.in.MaxTokens
	}
	return 32768
}

func (l *loop) run() {
	var schemas []llm.ToolSchema
	if l.in.Tools != nil {
		schemas = l.in.Tools.Schemas()
		// Deferred tools stay in the registry (callable via ExecuteExtraTool) but
		// their schemas are withheld from the model to save context tokens.
		if len(l.in.DeferredTools) > 0 {
			schemas = filterToolSchemas(schemas, l.in.DeferredTools)
		}
	}
	// F405: Hand the session's immutable prompt prefix (System, DynamicBoundary,
	// Tools, SystemReminder) to Compactor so AutoCompact forks the cached prefix.
	if setter, ok := l.in.Compactor.(summaryPrefixSetter); ok {
		setter.SetSummaryPrefix(l.in.System, l.in.DynamicBoundary, schemas, l.in.SystemReminder)
	}
	l.turnCount = 1 // the first model call is turn 1
	l.boundaryCount = countBoundaries(l.messages)
	l.startTime = time.Now() // wall-clock baseline for MaxDuration
	// toolCtx carries the MaxDuration deadline so a tool that overruns the wall-clock
	// budget is interrupted mid-flight (rather than the run only noticing at the next
	// turn boundary, which a hung tool never reaches). On interrupt the loop enters the
	// wrap-up phase on the live parent ctx instead of aborting — see the tools branch.
	//
	// F262/R317: armed through the helper and released through the LIVE field, so the
	// reactive-compact retry below can re-arm a deadline drainAbandonedExec cancelled
	// without leaving the earlier arm's timer registered until run() returns.
	l.bindToolDeadline()
	defer l.releaseToolDeadline()
	// The wrap-up grace context is owned here so it can never outlive the loop.
	defer l.stopSettleTools()
	iterations := 0
	for {
		if l.ctx.Err() != nil {
			l.finish(ReasonAbortedStreaming, l.ctx.Err(), "")
			return
		}
		// Defensive backstop against a pathological recovery/continuation loop.
		// turnCount itself only counts tool-turns (below); every continuation path
		// is individually bounded, so this guard should never fire in practice.
		iterations++
		if iterations > maxLoopIterations {
			l.finish(ReasonMaxTurns, nil, "")
			return
		}

		// Non-destructive proactive compaction (MicroCompact → AutoCompact).
		if l.in.Compactor != nil {
			l.messages = l.in.Compactor.Pre(l.ctx, l.messages, l.lastInputTokens)
			l.recordNewBoundary()
		}

		usageBefore := l.usage
		asst, exec, stopReason, streamErr, consumerStopped, aborted := l.streamAndExecute(schemas)
		if consumerStopped {
			return
		}
		if streamErr != nil {
			// F254/R312: EVERY exit below finalizes the run WITHOUT exec.finish(), so
			// any tool the executor already started (it starts tools while the rest of
			// the message is still streaming) would keep its KindToolUse and never
			// produce a KindToolResult — the host shows it "执行中" forever and
			// TodoWrite's {}-truncation class went with it. Close the executor first:
			// drain the in-flight results that exist, synthesize the rest.
			//
			// The model never receives these results (this turn is discarded and the
			// run ends), but the transcript must still pair every tool_use, which is
			// exactly the invariant F244/R276 established for drainSynthetic.
			//
			// Bounded: when toolCtx is still alive (an ordinary provider error), a
			// started tool may legitimately still be running — a resumed continuation is
			// modelled through the interrupt grace, so stop the tools at the same
			// boundary finish() uses (cancel the run's own deadline ctx if it has one,
			// else give them interruptGrace) instead of blocking the run on a
			// multi-minute Bash.
			if !drainAbandonedExec(exec, l, streamExecAbandonedTool, interruptGrace) || l.stopped {
				return
			}
			if l.ctx.Err() != nil {
				l.finish(ReasonAbortedStreaming, l.ctx.Err(), "")
				return
			}
			// Reactive recovery from prompt-too-long: one forced AutoCompact, then retry.
			if l.in.Compactor != nil && l.in.Compactor.IsOverflow(streamErr) && !l.hasAttemptedReactiveCompact {
				l.hasAttemptedReactiveCompact = true
				if msgs, ok := l.in.Compactor.Reactive(l.ctx, l.messages); ok {
					l.messages = msgs
					l.recordNewBoundary()
					l.lastContinue = ContinueReactiveCompactRetry
					// F262/R317: this is the ONE continue that follows an early cancel of
					// toolCtx. drainAbandonedExec above cancelled the active deadline to
					// interrupt abandoned in-flight tools, and a cancelled context cannot
					// be revived — so without re-arming, EVERY subsequent round would build
					// its executor on a dead toolCtx.
					//
					// NC-08: during settlement (l.settling == true), do NOT call
					// bindToolDeadline() (which would overwrite the live wrap-up grace
					// with the already-expired MaxDuration deadline); re-arm the settlement
					// context from the remaining absolute settleStart + settleGraceUsed
					// instead. Either way the deadline stays ABSOLUTE, so a retry cannot
					// buy extra wall clock.
					if l.settling {
						l.rearmSettleTools()
					} else {
						l.bindToolDeadline()
					}
					continue
				}
				l.finish(ReasonPromptTooLong, streamErr, "")
				return
			}
			l.finish(ReasonModelError, streamErr, "")
			return
		}
		l.hasAttemptedReactiveCompact = false
		l.messages = append(l.messages, asst)
		turnUsage := usageDelta(usageBefore, l.usage)
		// The size the model just reported for its input, preferred by the
		// compactor over local estimation on the next turn's gate check.
		l.lastInputTokens = turnUsage.InputTokens + turnUsage.OutputTokens
		l.record(asst, turnUsage)
		// surface cumulative usage after each model turn so hosts can show live token
		// counts during a run (not just at the terminal event).
		if u := l.usage; u != (llm.Usage{}) {
			if !l.emit(Event{Kind: KindUsage, Usage: &u}) {
				return
			}
		}
		toolUses := asst.ToolUses()

		// max_tokens truncation with no tool calls → escalate / resume-recovery.
		// These continuations are retries of the same turn (they do not advance
		// turnCount).
		if stopReason == "max_tokens" && len(toolUses) == 0 {
			if l.handleMaxOutputTokens() {
				continue
			}
			// recovery exhausted: surface the truncated turn as completion.
		} else {
			l.maxOutputTokensOverride = 0
		}

		if len(toolUses) == 0 {
			// During the wrap-up phase, a natural stop ends the run with the ORIGINAL
			// budget reason (not "completed") — the run was budget-terminated; the
			// settlement is just a checkpoint. Skip the keep-working nudges below.
			if l.settling {
				// F243 (R277): a wrap-up turn that stops with NO tool call ends the
				// WHOLE run, so every settlement step the prompt listed AFTER the one
				// the model just answered in prose is silently dropped. F239 made that
				// sharper, not softer: it moved the finding verdict to item (1), so a
				// model answering "0 confirmed findings, nothing else" in plain text
				// now kills items (2)(3) — assets and facts — before they run. Before
				// F239 the finding was last, so prose only ever cost the finding.
				//
				// Fix: when the caller declared writeback tools and this wrap-up phase
				// has not yet executed ANY of them, grant ONE prose nudge naming the
				// missing writebacks instead of finishing. Both stop conditions are
				// deliberate:
				//
				//   · settleWroteBack — once a writeback HAS succeeded the phase is
				//     already checkpointing, so the run ends here exactly as before. A
				//     healthy wrap-up pays nothing for this guard.
				//   · maxSettleProseNudges — a hard cap of one, which is the loop proof:
				//     a model that only ever answers in prose still terminates on the
				//     next prose turn, one model round later.
				//
				// Deliberately NOT attempted: deciding whether the model "finished" or
				// "forgot". That is undecidable from prose, so the nudge never asserts
				// work is missing — it asks the model to either write back or confirm
				// it is done. The cost of a false nudge is one cheap model round inside
				// the existing grace.
				if l.shouldProseNudge() {
					l.settleProseNudges++
					nudge := llm.UserText(l.settleProseNudgeText())
					l.messages = append(l.messages, nudge)
					l.record(nudge, llm.Usage{})
					l.lastContinue = ContinueSettleProseNudge
					continue
				}
				l.finish(l.settleReason, nil, asst.Text())
				return
			}
			// Stop hooks: hard terminate, or force continue with injected errors.
			// stopHookActive prevents an always-blocking hook from looping forever
			// without an intervening tool-turn.
			if l.in.Hooks != nil && !l.stopHookActive {
				prevent, blocking, msg := l.in.Hooks.Stop(l.ctx, l.messages)
				if prevent {
					l.finish(ReasonStopHookPrevented, nil, msg)
					return
				}
				if len(blocking) > 0 {
					for _, b := range blocking {
						bm := llm.UserText(b)
						l.messages = append(l.messages, bm)
						l.record(bm, llm.Usage{})
					}
					l.stopHookActive = true
					l.lastContinue = ContinueStopHookBlocking
					continue
				}
			}
			l.stopHookActive = false
			// Surface any background-task completions before ending the turn; if any
			// landed, take another turn so the model can react to them.
			if l.injectTaskNotifications() {
				l.lastContinue = ContinueTaskNotification
				continue
			}
			// Token budget: nudge to keep working until ~90% / diminishing returns.
			if l.in.TokenBudget > 0 && l.checkBudgetContinue() {
				l.lastContinue = ContinueTokenBudget
				continue
			}
			l.finish(ReasonCompleted, nil, asst.Text())
			return
		}

		// Tools were executed during streaming; record their results.
		results := exec.results()
		// F243: a wrap-up round that already landed a declared writeback is
		// checkpointing, so a later prose turn ends the run as before. Interrupted
		// writebacks (synthesized as errors) do not count — that is the failure the
		// prose nudge exists for.
		if l.settling {
			l.markSettleWritebacks(results, toolUses)
		}
		resultMsg := llm.Message{Role: llm.RoleUser, Content: results}
		l.messages = append(l.messages, resultMsg)
		l.record(resultMsg, llm.Usage{})
		// Extra messages a tool injected after its result (e.g. the Skill tool's
		// instructions as an independent user message) are appended next so the
		// next model round sees them as standing guidance.
		for _, em := range exec.extraMessages() {
			l.messages = append(l.messages, em)
			l.record(em, llm.Usage{})
		}
		// Surface any background-task completions that landed during this turn so
		// the next model round sees them alongside the tool results.
		l.injectTaskNotifications()
		// Parent-ctx cancellation (pause / planner kill / shutdown) → real abort, no wrap-up.
		if l.ctx.Err() != nil {
			l.finish(ReasonAbortedTools, l.ctx.Err(), "")
			return
		}
		// aborted with the parent still alive ⇒ the run's own MaxDuration deadline (on
		// toolCtx) interrupted an in-flight tool. Enter the wrap-up phase on the live
		// parent ctx instead of dying, so a run whose tool overran the wall-clock budget
		// still checkpoints its findings. Mid-tool interrupts are always time-driven
		// (MaxTurns is only ever checked at the turn boundary), hence ReasonTimeout.
		if aborted {
			if l.settling {
				l.finish(l.settleReason, nil, "")
				return
			}
			if l.beginSettlement(ReasonTimeout, &schemas) {
				// Wrap-up runs on the LIVE parent ctx so a budget-expired run can still
				// checkpoint its findings — but tools get a fresh wrap-up grace, so a
				// settlement tool that hangs cannot pin the run forever. ReasonTimeout is
				// unfinished by definition (the run never completed), so no turn
				// attribution is lost by cutting the tool here.
				l.boundSettleTools()
				l.lastContinue = ContinueNextTurn
				continue
			}
			l.finish(ReasonTimeout, nil, "")
			return
		}

		// next_turn: only tool-turns advance turnCount.
		l.stopHookActive = false // a real turn happened; stop hooks may fire fresh
		if l.settling {
			// wrap-up phase: bounded by its own small turn budget. When spent, finish
			// with the original budget reason (not "completed").
			l.settleTurn++
			// F241: per-round observability. "Window left" is what tells an operator
			// whether the remaining mandatory writebacks still fit — the exact number
			// R269 could not get from the old logs.
			left := l.settleLeft()
			log.Printf("[settle] 第 %d/%d 轮完成，窗口剩余=%s，估算还能装 %d 轮",
				l.settleTurn, l.settleMaxTurns(), left, l.settleTurnsThatFit())
			if l.settleTurn >= l.settleMaxTurns() {
				log.Printf("[settle] 轮数预算用尽(%d 轮)按 %v 收尾；窗口剩余=%s",
					l.settleMaxTurns(), l.settleReason, left)
				l.finish(l.settleReason, nil, "")
				return
			}
			// The grace may have expired while this turn's tools ran. Refuse to start a
			// further wrap-up round it can no longer bound — the next round's tools would
			// be interrupted on arrival, wasting a model round and truncating the
			// checkpoint. Cutting here is the same checkpoint-over-pinning call as the
			// in-flight case, and the turn that already completed still counts.
			if l.settleToolsExpired() {
				log.Printf("[settle] 工具窗已耗尽(%s)，停止后续收尾轮；已完成 %d 轮(轮数预算 %d 未用尽)",
					l.settleGraceUsed, l.settleTurn, l.settleMaxTurns())
				l.finish(l.settleReason, nil, "")
				return
			}
			l.lastContinue = ContinueNextTurn
			continue
		}
		// Primary budgets are checked HERE, at the turn boundary — never mid-stream —
		// so a turn is not aborted in flight (that would surface as an abort/error).
		// On hit, optionally run the wrap-up phase before finishing.
		nextTurn := l.turnCount + 1
		hitTurns := l.in.MaxTurns > 0 && nextTurn > l.in.MaxTurns
		hitTime := l.in.MaxDuration > 0 && time.Since(l.startTime) >= l.in.MaxDuration
		if hitTurns || hitTime {
			reason := ReasonMaxTurns
			if hitTime && !hitTurns {
				reason = ReasonTimeout
			}
			if l.beginSettlement(reason, &schemas) {
				// Same wrap-up grace as the mid-tool interrupt above: a MaxTurns/Timeout
				// settlement whose tool hangs must not outlive its budget.
				l.boundSettleTools()
				l.lastContinue = ContinueNextTurn
				continue
			}
			l.finish(reason, nil, "")
			return
		}
		l.turnCount = nextTurn
		l.lastContinue = ContinueNextTurn
	}
}

// settleMaxTurns is the wrap-up phase's own turn budget (default 2).
func (l *loop) settleMaxTurns() int {
	if l.in.Settlement != nil && l.in.Settlement.MaxTurns > 0 {
		return l.in.Settlement.MaxTurns
	}
	return 2
}

// defaultSettleGrace is the wrap-up phase's wall-clock budget when the caller does
// not set Settlement.GraceBudget. Sized like server.settleDrainGrace (90s), which
// already bounds the engine's own wait for a run to unwind: wrap-up must fit
// inside that wait or the engine's hard cancel lands mid-checkpoint, so the run
// would be cut off before it can write its findings back. Generation, not the
// number, is what matters here — 90s is generous for a wrap-up turn that is
// normally a handful of tool calls.
const defaultSettleGrace = 90 * time.Second

// settleGrace is the wall-clock budget granted to wrap-up TOOL execution.
func (l *loop) settleGrace() time.Duration {
	if l.in.Settlement != nil && l.in.Settlement.GraceBudget > 0 {
		return l.in.Settlement.GraceBudget
	}
	return defaultSettleGrace
}

// boundSettleTools gives the wrap-up phase a fresh wall-clock budget for tool
// execution, replacing the run's MaxDuration deadline (which has already fired by
// the time wrap-up begins, or is imminent when wrap-up follows a MaxTurns hit).
//
// MaxTurns alone cannot bound this phase: settleTurn advances only after a tool
// call RETURNS, so a settlement tool that never returns pins the run forever — the
// loop's maxLoopIterations backstop is checked between iterations and is never
// reached (measured 8s+ past a 200ms budget, blocked in exec.finish). The grace is
// derived from l.ctx, so a parent cancellation (pause / planner kill / shutdown)
// still cancels wrap-up immediately.
//
// Note what this deliberately does NOT do: it never turns the wrap-up phase into
// an abort. A grace that expires while a tool is in flight is handled exactly like
// the run's own MaxDuration expiry — interrupted results are synthesized and the
// loop finishes with settleReason — so the wrap-up turn already streaming still
// delivers its final answer.
func (l *loop) boundSettleTools() {
	if l.stopSettleTool != nil {
		l.stopSettleTool()
		l.stopSettleTool = nil
	}
	l.toolCtx = l.ctx
	if grace := l.settleGrace(); grace > 0 {
		l.toolCtx, l.stopSettleTool = context.WithTimeout(l.ctx, grace)
		l.settleStart = time.Now()
		l.settleGraceUsed = grace
		// F241: the window and the turn budget are granted by two different owners
		// (GraceBudget here, Settlement.MaxTurns in the loop). Log both together so a
		// mismatch is visible in production instead of inferred from writeback counts.
		log.Printf("[settle] 收尾开始 reason=%v 工具窗=%s 轮数预算=%d 窗口来自调用方=%v",
			l.settleReason, grace, l.settleMaxTurns(), l.in.Settlement != nil && l.in.Settlement.GraceBudget > 0)
	}
}

// stopSettleTools releases the wrap-up grace context (idempotent). Called from
// finish() and deferred from run() so the timer never outlives the loop.
func (l *loop) stopSettleTools() {
	if l.stopSettleTool != nil {
		l.stopSettleTool()
		l.stopSettleTool = nil
	}
}

// rearmSettleTools rebuilds the wrap-up tool context from the remaining absolute
// settlement deadline (settleStart + settleGraceUsed) after a reactive-compaction
// retry during settlement (NC-08). The previous timer is released first, and the
// deadline stays absolute so a retry never grants extra wrap-up wall clock.
func (l *loop) rearmSettleTools() {
	l.stopSettleTools()
	l.toolCtx = l.ctx
	if !l.settleStart.IsZero() && l.settleGraceUsed > 0 {
		l.toolCtx, l.stopSettleTool = context.WithDeadline(l.ctx, l.settleStart.Add(l.settleGraceUsed))
	}
}

// settleLeft is the wall-clock budget still available to wrap-up tools (0 once the
// grace has fired). F241 observability: the old logs could not answer "how many
// writebacks still fit", which is why the 90s-vs-10-round mismatch stayed invisible.
func (l *loop) settleLeft() time.Duration {
	if l.settleStart.IsZero() || l.settleGraceUsed <= 0 {
		return 0
	}
	if left := l.settleGraceUsed - time.Since(l.settleStart); left > 0 {
		return left.Round(time.Second)
	}
	return 0
}

// settleTurnsThatFit estimates how many more wrap-up rounds the remaining window can
// still bound, using the measured production median LLM round trip (~14s, b22
// p50=10.4s) plus a nominal tool slice. It is a HINT for logs only — never consulted
// for control flow, so a wrong estimate cannot change behaviour.
func (l *loop) settleTurnsThatFit() int {
	const nominalRound = 16 * time.Second // p50 LLM 10.4s + ~2s tool, rounded up
	left := l.settleLeft()
	if left <= 0 {
		return 0
	}
	return int(left / nominalRound)
}

// settleToolsExpired reports whether the wrap-up grace has already fired while the
// parent is still live (a parent cancellation is a real abort, handled earlier).
// Used to refuse starting a further wrap-up round that no longer has a wall-clock
// bound: without it the next round's tools would be interrupted on arrival (their
// ctx is already expired), which wastes a model round and truncates the checkpoint
// for no benefit. The grace context is left in place rather than swapped out, so
// nothing downstream is ever handed a fabricated context.
func (l *loop) settleToolsExpired() bool {
	return l.settling && l.ctx.Err() == nil && l.toolCtx.Err() != nil
}

// beginSettlement enters the wrap-up phase when configured: injects the caller's
// prompt as a harness-injected user turn and enforces DisabledTools at execution
// time (keeping req.Tools byte-stable for KV prefix caching; F405), so a
// budget-terminated run can checkpoint its findings. Returns false when no
// settlement is configured (caller then finishes immediately).
func (l *loop) beginSettlement(reason TerminalReason, schemas *[]llm.ToolSchema) bool {
	s := l.in.Settlement
	if s == nil {
		return false
	}
	prompt := s.promptFor(reason)
	if prompt == "" {
		return false
	}
	msg := llm.HarnessUserText(prompt)
	l.messages = append(l.messages, msg)
	l.record(msg, llm.Usage{})
	l.settling = true
	l.settleReason = reason
	l.settleTurn = 0
	// F243: the prose-nudge guard is scoped to THIS wrap-up phase.
	l.settleWroteBack = false
	l.settleProseNudges = 0
	// F405: Do NOT strip s.DisabledTools from *schemas (req.Tools). Tools sit at
	// offset 0 of the prompt template, so removing tools at peak context busts
	// 100% of the KV prefix cache. Settlement.DisabledTools is already enforced
	// at runtime by newStreamExec + execOneUnsafe (streaming.go:69-75,
	// tools.go:100-157), which rejects disabled tool calls explicitly.
	_ = schemas
	return true
}

// filterToolSchemas returns schemas with the named tools removed.
func filterToolSchemas(schemas []llm.ToolSchema, disabled []string) []llm.ToolSchema {
	block := make(map[string]bool, len(disabled))
	for _, d := range disabled {
		block[d] = true
	}
	out := make([]llm.ToolSchema, 0, len(schemas))
	for _, s := range schemas {
		if !block[s.Name] {
			out = append(out, s)
		}
	}
	return out
}

// handleMaxOutputTokens implements the escalate→recover(3×) flow. Returns true
// if it injected a recovery and the loop should continue.
func (l *loop) handleMaxOutputTokens() bool {
	if l.in.EscalateMaxTokens && l.maxOutputTokensOverride == 0 {
		l.maxOutputTokensOverride = escalatedMaxTokens
		l.lastContinue = ContinueMaxOutputTokensEscalate
		return true
	}
	if l.maxOutputTokensRecoveryCount < maxOutputTokensRecoveryLimit {
		nudge := llm.UserText(
			"Output token limit hit. Resume directly — no apology, no recap of what you already wrote. Continue exactly where you left off.")
		l.messages = append(l.messages, nudge)
		l.record(nudge, llm.Usage{})
		l.maxOutputTokensRecoveryCount++
		l.maxOutputTokensOverride = 0
		l.lastContinue = ContinueMaxOutputTokensRecovery
		return true
	}
	return false
}

// checkBudgetContinue continues with a nudge while under 90% of budget and not
// in diminishing returns; otherwise stops.
func (l *loop) checkBudgetContinue() bool {
	budget := l.in.TokenBudget
	if budget <= 0 || l.in.AgentID != "" { // subagents have no budget
		return false
	}
	turnTokens := l.usage.OutputTokens
	delta := turnTokens - l.budget.lastGlobalTurnTokens
	diminishing := l.budget.continuationCount >= 3 && delta < budgetDiminishingThreshold && l.budget.lastDeltaTokens < budgetDiminishingThreshold
	if !diminishing && turnTokens < budget*budgetCompletionThresholdNum/budgetCompletionThresholdDen {
		l.budget.continuationCount++
		l.budget.lastDeltaTokens = delta
		l.budget.lastGlobalTurnTokens = turnTokens
		pct := 0
		if budget > 0 {
			pct = turnTokens * 100 / budget
		}
		nudge := llm.UserText(fmt.Sprintf(
			"You have used %d%% of your token budget for this task (%d/%d output tokens). Keep going and finish the task; wrap up before the budget is exhausted.",
			pct, turnTokens, budget))
		l.messages = append(l.messages, nudge)
		l.record(nudge, llm.Usage{})
		return true
	}
	return false
}

// Todo system-reminder throttle defaults (mirror claude-code's TODO_REMINDER_CONFIG).
const (
	defaultTodoTurnsSinceWrite = 10
	defaultTodoTurnsBetween    = 10
)

func (l *loop) todoTurnsSinceWrite() int {
	if l.in.TodoReminderTurnsSinceWrite > 0 {
		return l.in.TodoReminderTurnsSinceWrite
	}
	return defaultTodoTurnsSinceWrite
}

func (l *loop) todoTurnsBetween() int {
	if l.in.TodoReminderTurnsBetweenReminder > 0 {
		return l.in.TodoReminderTurnsBetweenReminder
	}
	return defaultTodoTurnsBetween
}

// maybeInjectTodoReminder appends a todo <system-reminder> user message to the
// history when the model has gone long enough without touching TodoWrite and
// without a recent reminder. Throttle turns are derived from the API-visible
// window (post-boundary) so a reminder re-appears after compaction drops the
// prior one. No-op when todos are disabled or the list is empty.
func (l *loop) maybeInjectTodoReminder() {
	if l.in.Todos == nil {
		return
	}
	todos := l.in.Todos.List()
	if len(todos) == 0 {
		return
	}
	sinceWrite, sinceReminder := todoReminderTurnCounts(llm.MessagesForAPI(l.messages))
	if sinceWrite < l.todoTurnsSinceWrite() || sinceReminder < l.todoTurnsBetween() {
		return
	}
	body := tool.RenderTodoReminder(todos)
	if body == "" {
		return
	}
	msg := llm.TodoReminderMessage(body)
	l.messages = append(l.messages, msg)
	l.record(msg, llm.Usage{})
}

// todoReminderTurnCounts scans messages (most-recent first) and returns the
// number of assistant turns since the last TodoWrite tool_use and since the last
// todo reminder. The turn that contains the TodoWrite is not itself counted (so
// the call turn reads as 0). A never-seen event yields the total assistant-turn
// count (effectively "long ago").
func todoReminderTurnCounts(msgs []llm.Message) (sinceWrite, sinceReminder int) {
	foundWrite, foundReminder := false, false
	for i := len(msgs) - 1; i >= 0; i-- {
		m := msgs[i]
		if !foundReminder && llm.IsTodoReminder(m) {
			foundReminder = true
			continue
		}
		if m.Role != llm.RoleAssistant {
			continue
		}
		if !foundWrite {
			if messageHasToolUse(m, "TodoWrite") {
				foundWrite = true
			} else {
				sinceWrite++
			}
		}
		if !foundReminder {
			sinceReminder++
		}
	}
	return
}

func messageHasToolUse(m llm.Message, name string) bool {
	for _, b := range m.Content {
		if b.Type == llm.BlockToolUse && b.Name == name {
			return true
		}
	}
	return false
}

// incompleteToolInput is the result text the model gets for a tool_use whose
// streamed arguments never completed (see finalizeTool). It is a distinct
// sentinel — NOT the generic interruptedTool — so a truncated model turn is
// self-evident in the transcript instead of looking like a real empty call.
const incompleteToolInput = "工具调用未执行：本次模型输出在该调用的参数中途被截断，参数不是完整的 JSON（为避免把半截入参当合法空入参执行而按错误收口）"

// streamExecAbandonedTool is the synthetic result finish() would NOT emit when
// streamAndExecute bails on a model-stream error: that path returns the exec to
// run(), which then finalizes the run WITHOUT ever calling exec.finish(). Any tool
// the executor already started would therefore be left with a KindToolUse and no
// KindToolResult — an orphan (F254/R312). drainAbandoned closes it.
const streamExecAbandonedTool = "工具执行被中断：本轮模型流在收尾前报错，工具结果未能取回"

// addInvalidToolUse registers a tool_use whose streamed arguments never became
// valid JSON as an already-terminal ERROR result: it is never queued, never run.
//
// F254/R312: finalizeTool used to overwrite such an input with "{}" and hand it to
// exec.add, so an incomplete call executed as a LEGITIMATE empty-argument call.
// For TodoWrite that is destructive — TodoWrite replaces the whole todo list, so
// one truncated model turn silently CLEARED it (which is why F243 kept having to
// nudge). Producing an error result instead means the model is told the arguments
// never completed and cannot mistake it for a real empty call.
//
// This lives here rather than in streaming.go (F253 owns that file this round) and
// uses only what streamExec already exposes — tools/mu are package-level fields.
// Set the result status directly, because there is nothing to execute: the entry
// is born finished, so pending()/stillExecuting() must not wait on it, while
// drain() must still EMIT it (the host received a KindToolUse and is owed the
// matching tool_result). stInterrupted is exactly that state — drain() emits it,
// drainSynthetic() leaves its recorded result alone, and results() reports it.
func addInvalidToolUse(exec *streamExec, block llm.ContentBlock, msg string) {
	exec.mu.Lock()
	exec.tools = append(exec.tools, &tracked{
		block:  block,
		safe:   true,
		status: stInterrupted,
		result: llm.ToolResultText(block.ID, msg, true),
	})
	exec.mu.Unlock()
}

// noInputSchema reports whether the resolved tool (haveT) legitimately takes an
// EMPTY argument object — i.e. its schema declares no required property.
//
// This is the only safe discriminator for "the argument stream is empty"
// (F267/R320). An empty stream means one of two very different things:
//
//	(a) the model was cut off before it emitted a single byte — a truncated
//	    call that must NOT run (F254/R312); or
//	(b) the tool has no arguments, so the provider sends no argument event at
//	    all — llm/openai.go deliberately drops `arguments == ""` — and the call
//	    is complete and must run.
//
// The stream cannot tell them apart; the schema can. A tool that REQUIRES a
// property (TodoWrite requires `todos`) cannot be meaningfully called with
// nothing, so an empty stream for it is (a). A tool that requires nothing is
// fully satisfied by '{}', so an empty stream for it is (b).
//
// Deliberately schema-driven rather than a hardcoded name list: a new zero-arg
// tool must work the day it is registered, without editing the harness. An
// unknown or unreadable schema returns false (fail closed — it still gets the
// truncation error, which is the safe side of the ambiguity).
func noInputSchema(t tool.CoreTool, haveT bool) bool {
	if !haveT || t == nil {
		return false
	}
	schema := t.InputSchema()
	if schema == nil {
		return false
	}
	// A schema that constrains anything beyond an object is not "no input".
	if typ, _ := schema["type"].(string); typ != "" && typ != "object" {
		return false
	}
	for _, req := range requiredNames(schema["required"]) {
		if req != "" {
			return false
		}
	}
	return true
}

// requiredNames normalises a schema's `required` value, which hosts may express
// as []any (the documented JSON-schema shape) or []string.
func requiredNames(v any) []string {
	switch r := v.(type) {
	case []any:
		out := make([]string, 0, len(r))
		for _, e := range r {
			if s, ok := e.(string); ok {
				out = append(out, s)
			}
		}
		return out
	case []string:
		return r
	}
	return nil
}

// bindToolDeadline arms l.toolCtx for tool execution and returns the release func.
//
// toolCtx carries the run's MaxDuration deadline. F254's abandonment path is the
// ONLY place that ever cancels it early (drainAbandonedExec → l.stopTool), and that
// cancel is irreversible: a cancelled context has no "re-arm". run() therefore owns
// exactly one live deadline at a time and this helper is the single place that
// (re)fills it, so the model never has to hand-roll the WithDeadline/registration
// pair and cannot get the release side wrong.
//
// Release is the separate releaseToolDeadline call, so run() holds ONE deferred
// release that always acts on the LIVE field: an earlier arm's timer is cancelled
// and forgotten the moment a new arm replaces it, and nothing keeps a stale
// CancelFunc past the deadline it belongs to.
//
// MaxDuration == 0 means "no wall-clock budget": toolCtx then ALIASES l.ctx (parent
// cancel still reaches tools) and stopTool is nil, which is exactly the pre-F254
// shape drainAbandonedExec's `l.stopTool != nil` guard relies on to never cancel a
// ctx this run does not own.
//
// The deadline is ABSOLUTE (startTime + MaxDuration), not a fresh window: re-arming
// after an early cancel must not extend the run's wall-clock budget. A run whose
// budget is already spent therefore re-arms a ctx that is already done — truthful,
// and bounded: the next turn boundary hits hitTime and enters wrap-up, whose
// boundSettleTools installs a fresh grace ctx of its own.
func (l *loop) bindToolDeadline() {
	l.releaseToolDeadline()
	l.toolCtx = l.ctx
	if l.in.MaxDuration <= 0 {
		return // toolCtx IS ctx: nothing to own, nothing to release
	}
	l.toolCtx, l.stopTool = context.WithDeadline(l.ctx, l.startTime.Add(l.in.MaxDuration))
}

// releaseToolDeadline cancels and clears any deadline context this run owns.
func (l *loop) releaseToolDeadline() {
	if l.stopTool != nil {
		l.stopTool()
		l.stopTool = nil
	}
}

// drainAbandonedExec closes an executor that is being DISCARDED without finish().
//
// F254/R312: streamAndExecute returns as soon as the model stream errors, and
// run() then finalizes the turn on all three branches (aborted_streaming,
// prompt_too_long, model_error) WITHOUT ever calling exec.finish(). A tool that had
// already started — exec.add begins execution as soon as a tool_use block
// completes, while the rest of the message is still arriving — is therefore left
// with a KindToolUse and NO KindToolResult. The host renders that row as "执行中"
// forever. R312 measured the whole population: 640 of 382664 tool_use rows (0.17%)
// have no result, with three at 09:36:28/09:36:47/09:41:23 each exactly 31ms before
// a 终态 model_error terminal row.
//
// Order of operations is the trade-off finish() makes, in the same order:
//  1. drain() whatever is ALREADY ready, so a tool that genuinely completed
//     reports its own result (never rewrite a real outcome);
//  2. give in-flight tools a chance to return on their own — cancel the run's own
//     deadline ctx when it has one (l.stopTool) and wait at most grace. This is
//     what keeps an ordinary provider error from blocking the run on a multi-minute
//     Bash; a tool that honours ctx returns its own error, kept verbatim;
//  3. drainSynthetic the remainder as errors carrying msg.
//
// l.stopTool, never l.ctx: without MaxDuration the toolCtx IS the parent ctx, and
// cancelling that would abort work this run does not own. With a budget the
// deadline ctx belongs to the run, which is ending anyway.
//
// A tool still in stQueued is deliberately NOT started here: the run is over, and
// starting a side effect whose result can never be delivered is the F200
// false-negative shape. drainSynthetic reports it interrupted instead.
func drainAbandonedExec(exec *streamExec, l *loop, msg string, grace time.Duration) bool {
	if !exec.drain() {
		return false // consumer gone: nothing more can be delivered
	}
	if !exec.pending() {
		return true // nothing queued or in flight; drain() emitted what existed
	}
	if exec.stillExecuting() {
		// NC-08: during settlement, cancel the active wrap-up tool context
		// (stopSettleTool) rather than the main-phase stopTool.
		if l.settling {
			if l.stopSettleTool != nil {
				l.stopSettleTool()
			}
		} else if l.stopTool != nil {
			l.stopTool()
		}
	}
	deadline := time.NewTimer(grace)
	defer deadline.Stop()
	for exec.stillExecuting() {
		select {
		case <-exec.notify:
			if !exec.drain() {
				return false
			}
		case <-deadline.C:
			if !exec.drain() { // whatever landed in the meantime, then synthesize
				return false
			}
			return exec.drainSynthetic(msg)
		}
	}
	// Every in-flight tool returned on its own: drain its real results, then
	// synthesize only the ones that never started.
	if !exec.drain() {
		return false
	}
	return exec.drainSynthetic(msg)
}

// streamAndExecute runs one model completion, surfacing text/thinking, and feeds
// tool_use blocks to the streaming executor as they finish — so tools begin
// running while the rest of the message is still arriving. It returns the
// assembled assistant message, the executor, the stop reason, and flags.
// requestMessages builds the message array for one model request. A Compactor
// that implements ContextView takes over the projection entirely; otherwise the
// default working set (post-boundary, unpaired tool blocks dropped) is used.
// Either way l.messages is left untouched.
func (l *loop) requestMessages() []llm.Message {
	if v, ok := l.in.Compactor.(ContextView); ok {
		return v.View(l.ctx, l.messages)
	}
	return llm.MessagesForAPI(l.messages)
}

func (l *loop) streamAndExecute(schemas []llm.ToolSchema) (asst llm.Message, exec *streamExec, stopReason string, err error, consumerStopped, aborted bool) {
	l.maybeInjectTodoReminder()
	msgs := l.requestMessages()
	if l.in.SystemReminder != "" {
		msgs = append([]llm.Message{llm.UserText(l.in.SystemReminder)}, msgs...)
	}
	req := llm.CompletionRequest{
		System:          l.in.System,
		DynamicBoundary: l.in.DynamicBoundary,
		Messages:        msgs,
		Tools:           schemas,
		MaxTokens:       l.maxTokens(),
		Temperature:     l.in.Temperature,
	}
	if l.in.NonStreaming {
		return l.completeAndExecute(req)
	}
	exec = newStreamExec(l)
	acc := llm.NewAccumulator()

	var building bool
	var curID, curName string
	var curInput strings.Builder
	finalizeTool := func() bool { // false = consumer stopped
		if !building {
			return true
		}
		building = false
		verbatim := curInput.String() // pre-reset: R87's repair path needs the exact bytes
		raw := strings.TrimSpace(verbatim)
		curInput.Reset()
		// F254/R312: an incomplete argument stream is NOT a legitimate empty call.
		// The model turn was cut off before the tool_use's JSON finished (stream
		// error, max_tokens, or a truncated block). Rewriting it to "{}" and running
		// it executed the tool with a fabricated empty input — for TodoWrite, whose
		// only required field is `todos`, that is an EMPTY LIST, so one model error
		// silently wiped the whole todo list (which is why F243 kept having to nudge).
		//
		// EXCEPTION — AcceptsRawInput tools: noa's Compress deliberately declares
		// that it parses its own arguments so it can REPAIR a truncated call; it must
		// keep receiving the raw bytes verbatim (R87). For those (and ONLY those) the
		// bytes are handed through unchanged — never coerced to "{}" — so the repair
		// path still sees what actually arrived.
		//
		// Everything else: emit the tool_use (already announced) but terminalise it
		// as an ERROR the model must see, and NEVER run it. The incomplete raw text is
		// kept verbatim in the block so the transcript shows exactly what arrived.
		//
		// EXCEPTION 2 — zero-argument tools (F267/R320). The empty stream above is
		// ambiguous: "the model was cut off before any argument byte arrived" and
		// "this tool has no arguments at all, so the provider sent none" both present
		// as raw == "". They are distinguished by the TOOL, not by the stream: a tool
		// whose schema declares no required property legitimately takes an empty
		// object. Without this, SDKs that skip the input event for empty arguments
		// (llm/openai.go drops `arguments == ""`) made every zero-arg tool — TaskList,
		// EnterPlanMode — permanently uncallable: curInput stayed empty, raw == "",
		// and the call was rejected as truncation. Note the criterion is the schema's
		// `required`, NOT `raw == ""`/`raw == "{}"`: TodoWrite requires `todos`, so an
		// empty object there is still an incomplete call and still must not run
		// (executing it would wipe the list — F254's original defect).
		//
		// The executed block carries the canonical "{}" — the same normalisation the
		// non-streaming decoder applies to empty arguments (llm/openai.go) — so the
		// transcript records a legal empty call rather than a suspicious blank.
		if raw == "" || !jsonValid(raw) {
			var t tool.CoreTool
			haveT := false
			if l.in.Tools != nil {
				t, haveT = l.in.Tools.Get(curName)
			}
			in := []byte(raw)
			if haveT && acceptsRawInput(t) {
				in = []byte(verbatim) // verbatim, uncoerced (not TrimSpace'd, not "{}")
			} else if raw == "" && noInputSchema(t, haveT) {
				in = []byte("{}") // zero-arg tool: a legal empty call, not a truncated one
			} else {
				block := llm.ContentBlock{Type: llm.BlockToolUse, ID: curID, Name: curName, Input: []byte(raw)}
				if !l.emit(Event{Kind: KindToolUse, ToolUse: &block}) {
					return false
				}
				addInvalidToolUse(exec, block, incompleteToolInput)
				return exec.drain()
			}
			block := llm.ContentBlock{Type: llm.BlockToolUse, ID: curID, Name: curName, Input: in}
			if !l.emit(Event{Kind: KindToolUse, ToolUse: &block}) {
				return false
			}
			exec.add(block)
			return exec.drain()
		}
		block := llm.ContentBlock{Type: llm.BlockToolUse, ID: curID, Name: curName, Input: []byte(raw)}
		if !l.emit(Event{Kind: KindToolUse, ToolUse: &block}) {
			return false
		}
		exec.add(block)
		return exec.drain()
	}

	for ev, e := range l.deps.CallModel(l.ctx, req) {
		if e != nil {
			err = e
			break
		}
		if ev.Type == llm.SEToolInputJSON {
			if building {
				curInput.WriteString(ev.Text)
			}
			acc.Add(ev)
			continue
		}
		if !finalizeTool() {
			return asst, exec, "", nil, true, false
		}
		switch ev.Type {
		case llm.SETextDelta:
			if ev.Text != "" && !l.emit(Event{Kind: KindText, Text: ev.Text}) {
				return asst, exec, "", nil, true, false
			}
		case llm.SEThinkingDelta:
			if ev.Text != "" && !l.emit(Event{Kind: KindThinking, Text: ev.Text}) {
				return asst, exec, "", nil, true, false
			}
		case llm.SEToolUseStart:
			curID, curName, building = ev.ToolID, ev.ToolName, true
		}
		acc.Add(ev)
	}
	if !finalizeTool() {
		return asst, exec, "", nil, true, false
	}
	l.usage.Add(acc.Usage)
	asst = acc.Message()
	stopReason = acc.StopReason
	if err != nil {
		return asst, exec, stopReason, err, false, false
	}
	// F405: Record API completion before waiting on tools so long-running tools
	// accurately reflect elapsed prompt-cache idle time on the next turn.
	if rec, ok := l.in.Compactor.(apiCallRecorder); ok {
		rec.RecordAPICall(time.Now())
	}
	// Drain tools to completion (or synthesize on abort).
	cs, ab := exec.finish()
	if cs {
		return asst, exec, stopReason, nil, true, false
	}
	return asst, exec, stopReason, nil, false, ab
}

// completeAndExecute is the non-streaming counterpart of streamAndExecute's body.
// It performs a single non-streaming model call, then replays the assembled
// message as host events (thinking → text → each tool_use) and runs the same
// tool executor. The returned tuple matches streamAndExecute so the turn loop is
// oblivious to which path produced it. Usage is folded into l.usage exactly as
// the streaming accumulator does, so the loop's per-turn usage delta, KindUsage
// emission, and recorder all see identical numbers.
func (l *loop) completeAndExecute(req llm.CompletionRequest) (asst llm.Message, exec *streamExec, stopReason string, err error, consumerStopped, aborted bool) {
	exec = newStreamExec(l)
	msg, sr, usage, cerr := l.deps.CallModelSync(l.ctx, req)
	if cerr != nil {
		return asst, exec, "", cerr, false, false
	}
	l.usage.Add(usage)
	if rec, ok := l.in.Compactor.(apiCallRecorder); ok {
		rec.RecordAPICall(time.Now())
	}
	asst = msg
	stopReason = sr
	for _, b := range msg.Content {
		switch b.Type {
		case llm.BlockThinking:
			if b.Thinking != "" && !l.emit(Event{Kind: KindThinking, Text: b.Thinking}) {
				return asst, exec, stopReason, nil, true, false
			}
		case llm.BlockText:
			if b.Text != "" && !l.emit(Event{Kind: KindText, Text: b.Text}) {
				return asst, exec, stopReason, nil, true, false
			}
		case llm.BlockToolUse:
			block := b
			if !l.emit(Event{Kind: KindToolUse, ToolUse: &block}) {
				return asst, exec, stopReason, nil, true, false
			}
			exec.add(block)
			if !exec.drain() { // surface any results ready so far (FIFO)
				return asst, exec, stopReason, nil, true, false
			}
		}
	}
	// Drain tools to completion (or synthesize on abort).
	cs, ab := exec.finish()
	if cs {
		return asst, exec, stopReason, nil, true, false
	}
	return asst, exec, stopReason, nil, false, ab
}

func jsonValid(s string) bool {
	// minimal check used only to guard tool input assembly
	s = strings.TrimSpace(s)
	if s == "" {
		return false
	}
	depth := 0
	inStr := false
	esc := false
	for _, r := range s {
		if inStr {
			if esc {
				esc = false
			} else if r == '\\' {
				esc = true
			} else if r == '"' {
				inStr = false
			}
			continue
		}
		switch r {
		case '"':
			inStr = true
		case '{', '[':
			depth++
		case '}', ']':
			depth--
		}
	}
	return depth == 0 && !inStr
}
