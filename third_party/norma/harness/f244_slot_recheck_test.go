package harness

import (
	"context"
	"encoding/json"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

// F244 · R276's finding: the concurrency slot is acquired AFTER the ctx gate.
//
// F200 gated processQueue so a QUEUED tool never starts on a dead toolCtx. R276
// found the same false negative one step later: processQueue checks toolCtx, sets
// stExecuting, and starts `go e.run(t)`; run() then BLOCKS on e.l.sem and never
// re-checked. e.l.sem is held for as long as any in-flight tool runs, and several
// tools (todo.go / memory/tools.go / skill.go:119 / insert_assets) ignore their
// ctx entirely (`func(_ context.Context, ...)`), so a host that never returns
// keeps the slot busy while toolCtx dies. When the slot finally frees, the old
// run() went straight into execOne on a dead ctx: a ctx-ignoring write tool still
// COMMITS its transaction, then stYielded discards the result — the model is told
// "interrupted" while the write is durable. R193/F194's false negative, in a
// third position.
//
// R276 also overturned F240's "harm is small" note: no wg pairing means no
// deadlock and no lost count, but the outcome is NOT just a wasted slot — it is a
// business-correctness bug (a durable write the model can never see). F240's
// classification is upgraded to P1, which is what these tests lock down.
//
// Test-design note (F244 hardening, from the F243 owner's intermittent整包
// timeout report): these tests NEVER send on or receive from l.sem. Production
// releases a slot only via run()'s `defer func(){ <-e.l.sem }()`, so a test that
// also received from the same cap-1 channel was a SECOND competing consumer —
// whichever side the scheduler picked was a coin flip, and the loser blocked
// forever (a 15-minute package timeout instead of a clear failure). The slot is
// now observed, never contended for: a gated tool holds it, and every wait in
// these tests is bounded.

// f244Tool is a ctx-IGNORING tool: it records entry (the evidence), optionally
// sleeps past the deadline, and touches its side effect regardless of ctx — the
// shape of insert_assets' commit.
//
// The entry ctx error is recorded as a STRING, never as an atomic.Value holding a
// nil error: sync/atomic.Value panics on a nil store, and "entered on a live ctx"
// is exactly the benign case this fixture must be able to record.
type f244Tool struct {
	name    string
	safe    bool
	delay   time.Duration
	result  string
	started *atomic.Bool
	entered *atomic.Value // string: "" = not entered, "nil" = live ctx, else ctx.Err()
	side    *atomic.Bool
	onStart func()
	onDone  func()          // fired AFTER the side effect: the tool's own completion signal
	gate    <-chan struct{} // when non-nil, Call BLOCKS here (holds the slot) until closed
}

func (t *f244Tool) Name() string        { return t.name }
func (t *f244Tool) Description() string { return t.name }
func (t *f244Tool) Prompt() string      { return "" }
func (t *f244Tool) InputSchema() map[string]any {
	return map[string]any{"type": "object", "properties": map[string]any{}}
}
func (t *f244Tool) IsReadOnly(json.RawMessage) bool        { return false }
func (t *f244Tool) IsConcurrencySafe(json.RawMessage) bool { return t.safe }
func (t *f244Tool) CheckPermissions(context.Context, json.RawMessage, permission.Context) permission.Decision {
	return permission.Allowed()
}

func (t *f244Tool) Call(ctx context.Context, _ json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
	if t.started != nil {
		t.started.Store(true)
	}
	if t.entered != nil {
		if err := ctx.Err(); err != nil {
			t.entered.Store(err.Error())
		} else {
			t.entered.Store("nil")
		}
	}
	startedCh := t.onStart
	if startedCh != nil {
		startedCh()
	}
	if t.gate != nil {
		<-t.gate // hold the only slot, ignoring ctx — the in-flight tool of R276
	}
	if t.delay > 0 {
		time.Sleep(t.delay) // the commit: does NOT observe ctx
	}
	if t.side != nil {
		t.side.Store(true)
	}
	if t.onDone != nil {
		t.onDone()
	}
	return tool.Text(t.result), nil
}

// f244DeadCtxExecutor builds an executor whose toolCtx is cancellable and whose
// semaphore has room for ONE concurrent tool.
func f244DeadCtxExecutor(tools ...tool.CoreTool) (*loop, *streamExec, context.CancelFunc) {
	ctx, cancel := context.WithCancel(context.Background())
	l := &loop{
		ctx:     ctx,
		in:      QueryInput{Tools: tool.NewRegistry(tools...), PermissionMode: permission.ModeBypass},
		sem:     make(chan struct{}, 1),
		yield:   func(Event, error) bool { return true },
		toolCtx: ctx,
	}
	// newStreamExec snapshots l.toolCtx, exactly as streamAndExecute does.
	return l, newStreamExec(l), cancel
}

// f244WaitStatus waits (bounded) for t to reach want, returning the last status
// seen. Every wait in this file goes through it or a select with a timeout, so a
// defect can only ever produce a clear failure, never a hung package.
func f244WaitStatus(t *testing.T, e *streamExec, tr *tracked, want toolStatus) toolStatus {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	var got toolStatus
	for time.Now().Before(deadline) {
		e.mu.Lock()
		got = tr.status
		e.mu.Unlock()
		if got == want {
			return got
		}
		time.Sleep(2 * time.Millisecond)
	}
	return got
}

// f244WaitSignal waits (bounded) for ch to close/receive.
func f244WaitSignal(t *testing.T, ch <-chan struct{}, what string) {
	t.Helper()
	select {
	case <-ch:
	case <-time.After(5 * time.Second):
		t.Fatalf("timed out waiting for %s: the executor wedged", what)
	}
}

// TestF244NoExecOneAfterSlotAcquiredOnDeadCtx is the RED/GREEN case for R276,
// driven DIRECTLY through the executor so the window is deterministic:
//
//  1. "holder" is started and parks inside Call holding the ONLY slot (it ignores
//     ctx, exactly like todo/memory/skill/insert_assets);
//  2. the tool under test is added while toolCtx is still LIVE, so processQueue
//     legitimately promotes it to stExecuting and starts run(), which parks on the
//     semaphore send — the precise gap F200 cannot cover;
//  3. toolCtx is cancelled (the run's MaxDuration fires);
//  4. the holder is released, freeing the slot; run() wakes up and must REFUSE.
//
// Nothing here contends for the semaphore: the holder owns the slot and gives it
// back through production's own defer.
func TestF244NoExecOneAfterSlotAcquiredOnDeadCtx(t *testing.T) {
	var started, side atomic.Bool
	var entered atomic.Value

	gate := make(chan struct{})
	holderEntered := make(chan struct{})
	var holderOnce sync.Once
	holder := &f244Tool{
		name: "insert_assets_like_inflight", safe: true, result: "held",
		gate:    gate,
		onStart: func() { holderOnce.Do(func() { close(holderEntered) }) },
	}
	blk := &f244Tool{name: "insert_assets_like", safe: true, result: "WRITE LANDED",
		started: &started, entered: &entered, side: &side}
	l, e, cancel := f244DeadCtxExecutor(holder, blk)
	_ = l // the test never touches l.sem

	e.add(llm.ContentBlock{Type: llm.BlockToolUse, ID: "c1", Name: holder.name, Input: []byte(`{}`)})
	f244WaitSignal(t, holderEntered, "the holder to take the only slot")

	// toolCtx is still LIVE here, so this is the legitimate "queued and scheduled"
	// path: stExecuting + go run(t), whose semaphore send must park behind the holder.
	e.add(llm.ContentBlock{Type: llm.BlockToolUse, ID: "c2", Name: blk.name, Input: []byte(`{}`)})
	time.Sleep(50 * time.Millisecond) // let run() reach the semaphore send

	cancel()    // the deadline fires while the second tool waits for a slot
	close(gate) // the in-flight tool finally returns; run() wakes up HERE

	e.mu.Lock()
	tr := e.tools[1]
	e.mu.Unlock()

	if got := f244WaitStatus(t, e, tr, stInterrupted); got != stInterrupted {
		t.Fatalf("status=%v, want stInterrupted: the tool waited for a slot past the ctx and "+
			"must be settled as interrupted", got)
	}
	if started.Load() {
		t.Fatalf("R276 gap: execOne ran on a ctx that died while the tool waited for a slot "+
			"(entry ctx.Err()=%v). Its ctx-ignoring commit lands, but the result is discarded "+
			"via stYielded — the model is told interrupted while the write is durable (R193/F194)",
			entered.Load())
	}
	if side.Load() {
		t.Fatal("the tool's side effect landed even though it must never have been executed")
	}

	// ④ results() must report THIS tool as interrupted (an error), not drop it or
	// leave it to be re-synthesized.
	outs := e.results()
	if len(outs) != 2 {
		t.Fatalf("results()=%d blocks, want exactly 2 (one per tool_use)", len(outs))
	}
	refused := outs[1]
	if !refused.IsError || !strings.Contains(f244Text(refused), interruptedTool) {
		t.Fatalf("results() must report the refused tool as an interrupted error; got %#v", refused)
	}
	// It must not look unfinished: pending() would make finish() wait for work that
	// can never happen, burning the whole interrupt grace for nothing.
	if e.pending() {
		t.Fatal("an interrupted tool must not count as pending")
	}
}

// TestF244SlotIsNotLeaked is scenario ② — the one that must not regress. The
// refusal path returns EARLY instead of running the body, and its only release
// point is the `defer func(){ <-e.l.sem }()` registered before the check. A leaked
// slot lowers concurrency forever (the queue stalls); a double release silently
// raises it.
//
// The slot is inspected, never contended for: run() is called on the TEST
// goroutine with no other tool in flight, so when it returns the semaphore must
// be empty, and re-acquiring it must succeed WITHOUT blocking (non-blocking send
// probe). No receive is used, so there is no second consumer to race.
func TestF244SlotIsNotLeaked(t *testing.T) {
	var entered atomic.Value
	blk := &f244Tool{name: "probe", safe: true, result: "never", entered: &entered}
	l, e, cancel := f244DeadCtxExecutor(blk)
	cancel() // dead BEFORE the tool is even queued

	e.add(llm.ContentBlock{Type: llm.BlockToolUse, ID: "x1", Name: blk.name, Input: []byte(`{}`)})
	e.mu.Lock()
	tr := e.tools[0]
	e.mu.Unlock()
	if tr.status != stQueued {
		t.Fatalf("fixture: the F200 gate should have left the tool queued on a dead ctx; got %v", tr.status)
	}

	// Drive the slot path directly — exactly what the scheduler does on a live ctx.
	e.mu.Lock()
	tr.status = stExecuting
	e.mu.Unlock()
	e.run(tr) // returns only after its own deferred release

	if entered.Load() != nil {
		t.Fatalf("tool was entered with ctx.Err()=%v: it must never be executed", entered.Load())
	}
	e.mu.Lock()
	got, res := tr.status, tr.result
	e.mu.Unlock()
	if got != stInterrupted {
		t.Fatalf("status=%v, want stInterrupted (terminal, result owed to the host)", got)
	}
	if len(res.Content) == 0 || !strings.Contains(res.Content[0].Text, interruptedTool) || !res.IsError {
		t.Fatalf("refused tool must carry an interrupted error block; got %#v", res)
	}

	// ② Occupancy 0, and a NON-BLOCKING re-acquire proves the slot is usable
	// (a leaked slot would still be full, so this send would hit default).
	if n := len(l.sem); n != 0 {
		t.Fatalf("sem occupancy=%d after the refusal, want 0: the slot was not released "+
			"(queued tools would then never get one)", n)
	}
	select {
	case l.sem <- struct{}{}:
		// Take back exactly the token this probe just deposited: it is OUR token, so
		// this receive is structurally non-blocking. Kept non-blocking anyway so the
		// whole file contains no unbounded wait on a channel shared with production.
		select {
		case <-l.sem:
		default:
			t.Fatal("the probe's own token vanished: another goroutine is consuming the semaphore")
		}
	default:
		t.Fatal("could not acquire the freed slot: it leaked, so queued tools would block forever")
	}
}

// TestF244LiveRunIsUnchanged is scenario ③: on a LIVE toolCtx the re-check is a
// no-op, so ordinary concurrency must be unchanged — both tools run, in arrival
// order, each with its own result and no is_error flag.
func TestF244LiveRunIsUnchanged(t *testing.T) {
	var firstDone, secondDone atomic.Bool
	first := &f244Tool{name: "first", safe: true, delay: 20 * time.Millisecond,
		result: "FIRST-OK", side: &firstDone}
	second := &f244Tool{name: "second", safe: true, delay: 20 * time.Millisecond,
		result: "SECOND-OK", side: &secondDone}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(first, second),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		MaxConcurrency: 1,
	}
	term, _ := f244Run(t, in, [][]llm.StreamEvent{
		{
			{Type: llm.SEToolUseStart, ToolID: "c1", ToolName: "first"},
			{Type: llm.SEToolInputJSON, Text: `{}`},
			{Type: llm.SEToolUseStart, ToolID: "c2", ToolName: "second"},
			{Type: llm.SEToolInputJSON, Text: `{}`},
			{Type: llm.SEMessageDelta, StopReason: "tool_use"},
			{Type: llm.SEMessageStop},
		},
		textTurn("done"),
	})

	if !firstDone.Load() || !secondDone.Load() {
		t.Fatalf("a LIVE run stopped starting queued tools (first=%v second=%v): "+
			"the re-check must be a no-op while toolCtx is alive", firstDone.Load(), secondDone.Load())
	}
	if term.Reason != ReasonCompleted {
		t.Fatalf("reason=%v, want %v (a healthy run must still complete)", term.Reason, ReasonCompleted)
	}
	for id, want := range map[string]string{"c1": "FIRST-OK", "c2": "SECOND-OK"} {
		text, isErr, found := f244Result(t, term, id)
		if !found {
			t.Fatalf("no result for %s", id)
		}
		if isErr || !strings.Contains(text, want) {
			t.Fatalf("%s: model got %q isErr=%v; want %q", id, text, isErr, want)
		}
	}
}

// TestF244MultiQueuedToolsNeverStartOnDeadCtx is scenario ⑤ through the real turn
// loop: several tools compete for one slot while the deadline fires. The assertion
// is the race-free INVARIANT rather than "none started", because which goroutine
// wins the slot while the ctx is still alive is legitimately scheduler-dependent:
//
//   - no tool may ever be ENTERED with a dead ctx (that is the defect; RED shows
//     exactly it);
//   - every tool_use still gets exactly one result block, and every tool that never
//     ran is reported interrupted (no silent drops).
func TestF244MultiQueuedToolsNeverStartOnDeadCtx(t *testing.T) {
	holder := &f244Tool{name: "holder", safe: true, delay: 300 * time.Millisecond, result: "holder done"}
	queued := func(name string, entered *atomic.Value) *f244Tool {
		return &f244Tool{name: name, safe: true, result: name + " landed", entered: entered}
	}
	var e2, e3, e4 atomic.Value
	q2, q3, q4 := queued("q2", &e2), queued("q3", &e3), queued("q4", &e4)

	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("go")},
		Tools:          tool.NewRegistry(holder, q2, q3, q4),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		MaxDuration:    100 * time.Millisecond,
		MaxConcurrency: 1,
	}
	term, _ := f244Run(t, in, [][]llm.StreamEvent{
		{
			{Type: llm.SEToolUseStart, ToolID: "c1", ToolName: "holder"},
			{Type: llm.SEToolInputJSON, Text: `{}`},
			{Type: llm.SEToolUseStart, ToolID: "c2", ToolName: "q2"},
			{Type: llm.SEToolInputJSON, Text: `{}`},
			{Type: llm.SEToolUseStart, ToolID: "c3", ToolName: "q3"},
			{Type: llm.SEToolInputJSON, Text: `{}`},
			{Type: llm.SEToolUseStart, ToolID: "c4", ToolName: "q4"},
			{Type: llm.SEToolInputJSON, Text: `{}`},
			{Type: llm.SEMessageDelta, StopReason: "tool_use"},
			{Type: llm.SEMessageStop},
		},
		textTurn("done"),
	})
	time.Sleep(150 * time.Millisecond) // let every blocked run() reach its slot

	// The defect: a tool entered on an already-dead ctx.
	for id, v := range map[string]*atomic.Value{"c2": &e2, "c3": &e3, "c4": &e4} {
		if s := v.Load(); s != nil && s != "nil" {
			t.Fatalf("%s was entered on a DEAD ctx (ctx.Err()=%v): R276's false negative — its "+
				"commit lands while the model is told interrupted", id, s)
		}
	}
	// One result per tool_use — no silent drops.
	if ids := f244ResultIDs(t, term); len(ids) != 4 {
		t.Fatalf("tool_result blocks=%v, want one per tool_use (c1..c4)", ids)
	}
	// Every tool that never ran is reported interrupted, with is_error set.
	for id, v := range map[string]*atomic.Value{"c2": &e2, "c3": &e3, "c4": &e4} {
		if v.Load() != nil {
			continue // it ran legally on a live ctx; its own result stands
		}
		text, isErr, found := f244Result(t, term, id)
		if !found || !isErr || !strings.Contains(text, interruptedTool) {
			t.Fatalf("%s never ran and must be reported interrupted; got %q isErr=%v found=%v",
				id, text, isErr, found)
		}
	}
}

// f244Run drives one tool turn under a wall-clock budget with a hang guard.
func f244Run(t *testing.T, in QueryInput, turns [][]llm.StreamEvent) (*Terminal, time.Duration) {
	t.Helper()
	m := &scriptedModel{turns: turns}
	start := time.Now()
	done := make(chan *Terminal, 1)
	go func() { done <- drain(t, in, QueryDeps{CallModel: m.call}) }()
	select {
	case term := <-done:
		return term, time.Since(start)
	case <-time.After(10 * time.Second):
		t.Fatal("run never returned: the slot path lost its wall-clock bound")
		return nil, 0
	}
}

// f244Text flattens a tool_result block's text.
func f244Text(c llm.ContentBlock) string {
	var b strings.Builder
	for _, cc := range c.Content {
		b.WriteString(cc.Text)
	}
	return b.String()
}

// f244Result finds the tool_result the MODEL was handed for id.
func f244Result(t *testing.T, term *Terminal, id string) (text string, isError, found bool) {
	t.Helper()
	for _, msg := range term.Messages {
		for _, c := range msg.Content {
			if c.Type != llm.BlockToolResult || c.ToolUseID != id {
				continue
			}
			return f244Text(c), c.IsError, true
		}
	}
	return "", false, false
}

// f244ResultIDs lists the tool_result ids in the transcript, in order.
func f244ResultIDs(t *testing.T, term *Terminal) []string {
	t.Helper()
	var ids []string
	for _, msg := range term.Messages {
		for _, c := range msg.Content {
			if c.Type == llm.BlockToolResult {
				ids = append(ids, c.ToolUseID)
			}
		}
	}
	return ids
}
