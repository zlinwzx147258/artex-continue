package harness

import (
	"context"
	"fmt"
	"log"
	"runtime/debug"
	"sync"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/safego"
	"github.com/Autumn-27/norma/tool"
)

// streamExec is the streaming tool executor: tool_use blocks are registered as
// they finish streaming and begin executing immediately, subject to a FIFO +
// exclusivity rule — a concurrency-safe tool may run alongside other safe tools,
// but a non-safe tool requires exclusive access (no other tool executing) and
// blocks every tool queued behind it until it finishes. Results are yielded in
// arrival order; progress is yielded as soon as it arrives.
type streamExec struct {
	l *loop
	// toolCtx is the tool-execution context this executor was created under,
	// snapshotted once so processQueue can ask "may anything still start?" without
	// touching loop state. Snapshotting (rather than reading e.l.toolCtx) is
	// deliberate: processQueue runs on a TOOL goroutine from run()'s tail, and a
	// tool that outlived the interrupt grace can call it after the loop has already
	// swapped e.l.toolCtx for the wrap-up grace — reading the live field there would
	// be a data race. The snapshot is immutable for this executor's lifetime, and it
	// is accurate because the loop only swaps toolCtx between turns (boundSettleTools
	// runs after streamAndExecute has returned), so the value cannot change while a
	// streamExec is alive.
	toolCtx       context.Context
	disabledTools []string // snapshot of Settlement.DisabledTools when l.settling (immutable per executor)
	mu            sync.Mutex
	tools         []*tracked
	notify        chan struct{} // pinged when a tool completes or emits progress
}

type toolStatus int

const (
	stQueued toolStatus = iota
	stExecuting
	stCompleted
	stYielded
	// stInterrupted (F244/R276) marks a tool that was SCHEDULED (processQueue set
	// stExecuting and started run()) but never executed, because toolCtx died
	// before run() got its concurrency slot. Kept distinct from the two
	// look-alikes on purpose:
	//   - not stQueued: processQueue would start it again if a slot opened while
	//     the ctx came back (it cannot, but the status must still be terminal);
	//   - not stYielded: nothing has been emitted for it yet, so drain() must
	//     still emit its interrupted result in arrival order.
	// Appended last so the existing statuses keep their values.
	stInterrupted
)

type tracked struct {
	block  llm.ContentBlock
	safe   bool
	status toolStatus
	result llm.ContentBlock
	extra  []llm.Message // messages the tool injects after its result (Result.Extra)
	prog   []string
}

func newStreamExec(l *loop) *streamExec {
	var disabled []string
	if l.settling && l.in.Settlement != nil && len(l.in.Settlement.DisabledTools) > 0 {
		disabled = append([]string(nil), l.in.Settlement.DisabledTools...)
	}
	return &streamExec{l: l, toolCtx: l.toolCtx, disabledTools: disabled, notify: make(chan struct{}, 1)}
}

func (e *streamExec) ping() {
	select {
	case e.notify <- struct{}{}:
	default:
	}
}

// add registers a completed tool_use block and tries to start it.
//
// R101: this runs on the loop's own goroutine, reached straight from the model
// stream handler, and the tools here are HOST-supplied. IsConcurrencySafe is
// advisory scheduling metadata, so a host callback that panics while answering it
// must not be allowed to escape: an unrecovered panic in any goroutine is process
// fatal (it would kill every concurrent run in the host), and there is no reason
// to lose the run over a scheduling hint. The conservative answer with a broken
// hint is to treat the tool as NOT concurrency-safe — that only serializes it,
// which is always safe, whereas guessing "safe" could run a non-safe tool
// alongside others. The panic is logged with its full stack; the tool still runs.
func (e *streamExec) add(block llm.ContentBlock) {
	e.mu.Lock()
	safe := false
	if t, ok := e.l.in.Tools.Get(block.Name); ok {
		safe = isConcurrencySafeOrFalse(t, block)
	}
	e.tools = append(e.tools, &tracked{block: block, safe: safe})
	e.mu.Unlock()
	e.processQueue()
}

// isConcurrencySafeOrFalse answers the safety question, reporting false when the
// tool panics while answering it. Kept in its own function so the recovery is
// scoped to the metadata call and cannot swallow a panic from the caller.
func isConcurrencySafeOrFalse(t tool.CoreTool, block llm.ContentBlock) (safe bool) {
	defer func() {
		if r := recover(); r != nil {
			log.Printf("[harness] tool %s IsConcurrencySafe panic: %v\n%s", block.Name, r, debug.Stack())
			safe = false
		}
	}()
	return t.IsConcurrencySafe(block.Input)
}

// canStartLocked reports whether a tool with the given safety may start now.
//
// This answers SCHEDULING only (FIFO + exclusivity). Whether the run may start a
// tool at all is a separate question with a separate gate — see processQueue —
// because it must apply equally to safe and unsafe tools and because the answer
// is not per-tool.
func (e *streamExec) canStartLocked(safe bool) bool {
	for _, t := range e.tools {
		if t.status == stExecuting && (!safe || !t.safe) {
			return false
		}
	}
	return true
}

// processQueue starts every queued tool that may run, honoring FIFO: a non-safe
// tool that cannot start blocks the tools behind it.
//
// F200 (R165): it refuses to start ANYTHING once toolCtx is done.
//
// R165 measured the gap this closes: run()'s tail calls processQueue(), and
// canStartLocked never looked at ctx, so a tool could be STARTED after the run's
// wall-clock deadline had already fired — with the argument context already
// cancelled ("CONFIRMED: a tool is STARTED after the deadline, on an
// already-cancelled ctx"). A tool that does not observe ctx (insert_assets'
// handler is `func(_ context.Context, ...)`) then commits its DB transaction
// anyway, lands the write, and the model is told "tool execution interrupted":
// exactly R193's false negative, moved from in-flight tools to QUEUED ones. F194's
// interruptGrace cannot help here by construction — the grace only gives a tool
// that was ALREADY running a chance to return, and every queued tool started
// during the window is a brand-new commit racing a 100ms budget.
//
// Refusing, not just for non-safe tools: IsConcurrencySafe is SCHEDULING metadata
// ("may run alongside others"), not a side-effect promise. readTool happens to set
// both, but nothing in the contract stops a concurrent-safe tool from writing, and
// a tool started on a dead ctx is anyway a tool whose ctx-aware work fails
// instantly — it burns one slot to produce an error the caller could have
// predicted. The one honest outcome for a queued tool in a dead run is
// "interrupted", and that is what results()/drainSynthetic already report for a
// tool left in stQueued: no result is silently lost.
//
// This cannot starve a live run: it fires only when toolCtx.Err() != nil, and in
// that state finish() is already aborting the turn (parent cancel) or wrapping up
// on a FRESH grace context, which the next streamExec snapshots — see
// newStreamExec. A live ctx means the gate is a no-op and concurrency is unchanged.
func (e *streamExec) processQueue() {
	e.mu.Lock()
	if e.toolCtx != nil && e.toolCtx.Err() != nil {
		// Nothing new starts in a dead run. Left in stQueued on purpose: drain()
		// treats them as not-ready, stillExecuting() ignores them (the grace must not
		// wait for work that will never happen), and results() reports them
		// interrupted.
		e.mu.Unlock()
		return
	}
	var start []*tracked
	for _, t := range e.tools {
		if t.status != stQueued {
			continue
		}
		if e.canStartLocked(t.safe) {
			t.status = stExecuting
			start = append(start, t)
		} else if !t.safe {
			break
		}
	}
	e.mu.Unlock()
	for _, t := range start {
		go e.run(t)
	}
}

// interruptedTool is the one canonical text for a tool the run could not run to
// completion. Shared so call sites cannot drift: the model, the host event
// stream and the resumed transcript must agree on what happened.
const interruptedTool = "tool execution interrupted"

// settleInterrupted records that t was scheduled but never executed, keeping the
// result block the model must still receive. Called from run() on its own
// goroutine, so the whole update happens under e.mu and the state transition is
// atomic with respect to drain()/results().
//
// stInterrupted (not stYielded) because nothing has been emitted yet: drain() must
// still deliver this result, and drainSynthetic() must not have to guess whether a
// result exists.
func (e *streamExec) settleInterrupted(t *tracked) {
	e.mu.Lock()
	// F194 precedent: never rewrite a result that was already emitted. finish() can
	// synthesize "interrupted" (drainSynthetic → stYielded) while this goroutine is
	// still blocked on the slot; when it finally gets one, the run has ALREADY told
	// the host this tool was interrupted, and the two texts are identical anyway.
	// Leaving stYielded alone keeps host and model in agreement about one call.
	if t.status != stYielded {
		t.result = llm.ToolResultText(t.block.ID, interruptedTool, true)
		t.extra = nil
		t.status = stInterrupted
	}
	e.mu.Unlock()
	// Wake finish()'s wait so it re-drains immediately instead of sleeping on the
	// (already fired) toolCtx.Done case.
	e.ping()
	// The slot is released by run()'s defer AFTER this returns; asking the queue to
	// start more work here matches run()'s own tail (which also calls it before the
	// defer runs). With a dead toolCtx snapshot the F200 gate refuses everything, so
	// this is a no-op in practice — kept for the same reason run() keeps it: a slot
	// just stopped being busy.
	e.processQueue()
}

func (e *streamExec) run(t *tracked) {
	e.l.sem <- struct{}{} // bound concurrent tool execution
	defer func() { <-e.l.sem }()
	// F244/R276: re-check AFTER acquiring the slot. The gate at processQueue only
	// proves the tool was not started when it was QUEUED; e.l.sem can block for as
	// long as any in-flight tool holds a slot, and several tools
	// (todo/memory/skill/insert_assets) ignore their ctx entirely, so a host that
	// never returns keeps the slot occupied while toolCtx dies. Starting execOne on
	// a dead toolCtx would still COMMIT the tool's transaction and then discard the
	// result via stYielded — the run reports "interrupted" while the write is
	// already durable (R193/F194). Release the slot and mark the work interrupted
	// instead: nothing is executed, nothing is written, and the model is told the
	// truth.
	//
	// e.toolCtx (the snapshot), not e.l.toolCtx: this is a TOOL goroutine, and the
	// loop may have swapped the live field for the wrap-up grace since (see the
	// field comment / newStreamExec). Using the snapshot keeps this gate identical
	// to processQueue's and race-free.
	//
	// No manual release: unlike F240 (compaction, where Add ran before the send so
	// wg.Done had to be called by hand), this executor has no wg — the deferred
	// `<-e.l.sem` above is registered before this check, so a plain return is the
	// single, unconditional release point. Releasing twice would over-fill the
	// channel and silently raise the concurrency limit, so returning early (rather
	// than hand-rolling the release) is also the only safe shape here.
	if e.toolCtx != nil && e.toolCtx.Err() != nil {
		e.settleInterrupted(t)
		return
	}
	// R218: this goroutine is started by processQueue with a bare `go`, so the run's
	// own frames can never recover a panic raised here — before this barrier one bad
	// tool (harness/query.go's execOne guards the tool CALL, but not the progress
	// callback, the status bookkeeping, or the emit path below) killed the process.
	//
	// Settling `t` on the panic path is not optional: pending()/stillExecuting() read
	// this status, so leaving it stExecuting would keep finish() blocked until
	// toolCtx expired and then report the tool as "interrupted" — a lie about what
	// happened, since the tool may well have completed. Instead the panic is recorded
	// as this call's error result, which is what the model has to see, and the slot is
	// released through the normal path so the queue keeps draining.
	// RecoverThen, not a wrapped Recover: recover() only sees the panic when the
	// deferred function calls it directly.
	defer safego.RecoverThen("stream-exec", func(r any) {
		e.mu.Lock()
		if t.status != stYielded {
			t.result = llm.ToolResultText(t.block.ID, fmt.Sprintf(
				"Error: 工具 %s 执行框架内部错误：%v（本次调用已失败；请勿原样重试同一调用）", t.block.Name, r), true)
			t.extra = nil
			t.status = stCompleted
		}
		e.mu.Unlock()
		e.ping()
		// Release the freed slot so a queued tool is not left waiting behind a
		// worker that just died. A panic inside processQueue itself is caught by its
		// own guard; this is best-effort by design.
		safego.Do("stream-exec-requeue", e.processQueue)
	})
	res, extra := e.l.execOne(e.toolCtx, e.disabledTools, t.block, func(p tool.ProgressInfo) {
		e.mu.Lock()
		t.prog = append(t.prog, p.Message)
		e.mu.Unlock()
		e.ping()
	})
	e.mu.Lock()
	// F194: a tool that returns AFTER finish() already synthesized an interrupted
	// result must not overwrite it. The synthesized block was emitted to the host
	// as KindToolResult and is what results() reports; replacing it here would make
	// the host and the model disagree about the same call (one saw "interrupted",
	// the other a success). The grace in finish() makes this window residual, but a
	// genuinely hung tool can still cross it, and consistency is the honest answer
	// there: the run was told the tool was interrupted, so it stays interrupted.
	if t.status != stYielded {
		t.result = res
		t.extra = extra
		t.status = stCompleted
	}
	e.mu.Unlock()
	e.ping()
	e.processQueue() // a slot freed
}

// drain yields all ready progress and completed results in FIFO order. Stops at
// the first not-yet-finished non-safe tool. Returns false if the consumer broke.
//
// stInterrupted (F244/R276) is a TERMINAL state that still owes the host an event:
// the tool never ran, so nothing was emitted for it yet, but its (error) result is
// final. Treating it exactly like stCompleted — emit once, then stYielded — keeps
// the one-result-per-tool_use invariant while letting drainSynthetic() ignore it
// afterwards. Keeping it non-terminal here would be wrong twice over: the result
// would never reach the host, and results() would have to keep synthesizing a
// second, different block for the same id.
func (e *streamExec) drain() bool {
	e.mu.Lock()
	var evs []Event
	for _, t := range e.tools {
		for _, p := range t.prog {
			evs = append(evs, Event{Kind: KindProgress, Text: p})
		}
		t.prog = nil
		if t.status == stYielded {
			continue
		}
		if t.status == stCompleted || t.status == stInterrupted {
			t.status = stYielded
			r := t.result
			evs = append(evs, Event{Kind: KindToolResult, ToolResult: &r})
			continue
		}
		// status is queued/executing: a non-safe one preserves FIFO ordering.
		if !t.safe {
			break
		}
	}
	e.mu.Unlock()
	for _, ev := range evs {
		if !e.l.emit(ev) {
			return false
		}
	}
	return true
}

// pending reports whether any tool is still queued or executing.
//
// stInterrupted is deliberately NOT pending: its work will never happen (the ctx
// that would have driven it is dead), so waiting on it would burn finish()'s
// interrupt grace on a tool that can never produce anything new. Its result is
// already recorded; drain() emits it.
func (e *streamExec) pending() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, t := range e.tools {
		if t.status == stQueued || t.status == stExecuting {
			return true
		}
	}
	return false
}

// interruptGrace is how long finish() keeps waiting for ALREADY-RUNNING tools
// after toolCtx is cancelled, before synthesizing interrupted results.
//
// F194 (R193): cancelling toolCtx stops the tool's ctx-aware work, but it does
// NOT abort a transaction that is already committing. R193 measured insert_assets
// committing the asset rows 1ms / 9ms / 30ms AFTER the interrupt (ids 14294 at
// .706 vs interrupt .705; 14325-14327 at .818 vs .809; 14328-14329 at .371 vs
// .341). Without this grace the harness synthesized "tool execution interrupted"
// the instant the deadline fired, so the writes happened but the model never saw
// the asset ids and writes.Assets stayed 0 — a false negative, not a failure.
//
// The grace is deliberately tiny and strictly bounded: it only gives a tool that
// was ALREADY finishing a chance to report its own result. It is not a
// settlement budget, it does not restart cancelled work (the ctx stays dead, so
// a tool that honours ctx returns its own error immediately — which is kept
// verbatim), and a tool that is genuinely stuck costs at most this much extra
// wall clock before it is reported interrupted.
const interruptGrace = 100 * time.Millisecond

// finish drains to completion. It returns (consumerStopped, aborted): on context
// cancellation it synthesizes interrupted results for unfinished tools.
func (e *streamExec) finish() (consumerStopped, aborted bool) {
	for {
		if !e.drain() {
			return true, false
		}
		// toolCtx cancellation is either a parent cancel (pause/kill/shutdown) or the
		// run's own MaxDuration deadline firing on an in-flight tool. Either way we
		// synthesize interrupted results and report aborted; the turn loop then decides
		// (parent-cancel → abort, budget-only → wrap-up) via ctx vs toolCtx.
		if e.toolCtx != nil && e.toolCtx.Err() != nil {
			// F194: let a tool that is already committing finish and report itself,
			// so a write that DID land is not reported as "interrupted". Applies to
			// both interrupt sources — a parent cancel (pause/kill/shutdown) creates
			// exactly the same false negative in the resumed transcript.
			// NC-06: if the consumer stopped during grace draining, do NOT invoke
			// drainSynthetic (which would double-yield and panic iter.Seq2).
			if !e.awaitInterruptGrace() {
				return true, true
			}
			return !e.drainSynthetic(interruptedTool), true
		}
		if !e.pending() {
			if !e.drain() {
				return true, false
			}
			return false, false
		}
		var done <-chan struct{}
		if e.toolCtx != nil {
			done = e.toolCtx.Done()
		}
		select {
		case <-e.notify:
		case <-done:
		}
	}
}

// awaitInterruptGrace waits at most interruptGrace for the tools still in flight
// to return on their own, draining whatever becomes ready. It returns as soon as
// every tool has stopped executing. Returns false if the consumer stopped early
// while draining (NC-06).
//
// This can only shorten the set of tools reported as interrupted; it never
// upgrades an interrupted tool to success on its own — the tool's OWN result is
// what gets drained, so a tool that errors on cancellation keeps its error text
// (and its is_error flag). It also cannot hang the run: the deadline is
// interruptGrace, and the loop exits early once nothing is executing.
func (e *streamExec) awaitInterruptGrace() bool {
	deadline := time.NewTimer(interruptGrace)
	defer deadline.Stop()
	for {
		if !e.stillExecuting() {
			return true
		}
		select {
		case <-e.notify:
			if !e.drain() { // consumer stopped; caller must not yield again (NC-06)
				return false
			}
		case <-deadline.C:
			return true
		}
	}
}

// stillExecuting reports whether any tool is still running (queued tools cannot
// make progress: their ctx is dead, so only in-flight ones can return a result).
func (e *streamExec) stillExecuting() bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	for _, t := range e.tools {
		if t.status == stExecuting {
			return true
		}
	}
	return false
}

// drainSynthetic marks every not-yet-yielded tool with a synthetic error result
// and emits it. Returns consumer-not-stopped.
//
// stInterrupted (F244/R276) goes through the stCompleted arm: it already carries
// its FINAL result, so its own text is emitted rather than the caller's msg. That
// matters for honesty — a tool that was never started is "interrupted" for the
// same reason finish() is synthesizing anything at all, and re-synthesizing would
// throw away the more precise block the executor already built.
func (e *streamExec) drainSynthetic(msg string) bool {
	e.mu.Lock()
	var evs []Event
	for _, t := range e.tools {
		if t.status == stYielded {
			continue
		}
		if t.status == stCompleted || t.status == stInterrupted {
			t.status = stYielded
			r := t.result
			evs = append(evs, Event{Kind: KindToolResult, ToolResult: &r})
			continue
		}
		t.status = stYielded
		t.result = llm.ToolResultText(t.block.ID, msg, true)
		r := t.result
		evs = append(evs, Event{Kind: KindToolResult, ToolResult: &r})
	}
	e.mu.Unlock()
	for _, ev := range evs {
		if !e.l.emit(ev) {
			return false
		}
	}
	return true
}

// results returns one tool_result per tool in arrival order (synthesizing for
// any that never finished).
//
// F244/R276: stInterrupted is reported from t.result — its own recorded block —
// rather than synthesized here. The two are byte-identical today (settleInterrupted
// writes interruptedTool), but going through t.result is what makes the invariant
// checkable: one tool_use has exactly ONE result, decided once by whoever settled
// the tool, and results() merely reports it. A second synthesis point is how the
// host and the model start disagreeing about the same call.
func (e *streamExec) results() []llm.ContentBlock {
	e.mu.Lock()
	defer e.mu.Unlock()
	out := make([]llm.ContentBlock, len(e.tools))
	for i, t := range e.tools {
		if t.status == stCompleted || t.status == stYielded || t.status == stInterrupted {
			out[i] = t.result
		} else {
			out[i] = llm.ToolResultText(t.block.ID, interruptedTool, true)
		}
	}
	return out
}

// extraMessages returns, in tool arrival order, the extra messages tools chose
// to inject after their tool_result (Result.Extra). Empty for the common case
// where no tool injects anything.
func (e *streamExec) extraMessages() []llm.Message {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []llm.Message
	for _, t := range e.tools {
		// F253/R307: stInterrupted belongs here for the same reason drain() and
		// drainSynthetic() list it — it is a TERMINAL state that still owes the host
		// its event. Extra messages are part of what that tool produced, and the
		// caller must see them next to the result it already gets from results().
		//
		// Today this is a no-op: settleInterrupted() clears t.extra before setting the
		// status, so an interrupted tool's extra is always empty. That is exactly why
		// the omission was invisible — it relies on an IMPLICIT coupling between two
		// functions. Any future path that marks a tool interrupted without clearing
		// extra would silently drop those messages: no error, no log, no test. Naming
		// the status here makes the contract explicit instead of inferring it from a
		// call graph (cf. R307: this was the only status reader with no recorded
		// reason for excluding stInterrupted).
		if (t.status == stCompleted || t.status == stYielded || t.status == stInterrupted) && len(t.extra) > 0 {
			out = append(out, t.extra...)
		}
	}
	return out
}

func (e *streamExec) count() int {
	e.mu.Lock()
	defer e.mu.Unlock()
	return len(e.tools)
}
