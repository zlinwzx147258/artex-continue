package harness

import (
	"context"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// F253 · R307's second (latent) finding: extraMessages() is the SIXTH reader of
// toolStatus and the only one that did not account for stInterrupted.
//
// The five settled readers all handle it deliberately:
//
//	drain()          streaming.go — stCompleted || stInterrupted → emit → stYielded
//	drainSynthetic() streaming.go — same arm, emits the tool's OWN result
//	results()        streaming.go — reports t.result for it
//	pending()        streaming.go — commented exclusion (its work will never happen)
//	stillExecuting() streaming.go — commented exclusion (it is not running)
//
// extraMessages() instead gated on `stCompleted || stYielded` alone, with no note
// explaining the exclusion — so a tool settled as interrupted had its Extra
// messages silently dropped.
//
// Why that is HARMLESS TODAY and still worth fixing: settleInterrupted() sets
// `t.extra = nil` unconditionally, so an stInterrupted tool's extra slice is always
// empty and both implementations print the same thing. That is an IMPLICIT
// coupling, not a stated contract: any future path that sets stInterrupted without
// clearing extra loses the tool's Extra messages with no test and no log to notice
// it — the silent-discard shape (cf. F207's fail-open parse, R312's `_ =
// json.Unmarshal`). The fixture below IS that future path, built directly so the
// contract is checkable instead of inferred from a call graph.

// f253ExtraExec builds a bare executor. No tools are registered: these tests drive
// the status readers directly, because the point under test is the reader's
// decision table, not the scheduler that produces the status.
func f253ExtraExec(tools ...*tracked) *streamExec {
	ctx := context.Background()
	l := &loop{
		ctx:     ctx,
		sem:     make(chan struct{}, 4),
		yield:   func(Event, error) bool { return true },
		toolCtx: ctx,
	}
	e := &streamExec{l: l, toolCtx: ctx, notify: make(chan struct{}, 1)}
	e.tools = tools
	return e
}

// f253Tracked builds a tracked tool in the requested status with Extra set.
func f253Tracked(id string, st toolStatus, extra ...llm.Message) *tracked {
	return &tracked{
		block:  llm.ContentBlock{Type: llm.BlockToolUse, ID: id, Name: "skill"},
		status: st,
		result: llm.ToolResultText(id, "ok", false),
		extra:  extra,
	}
}

// f253Msgs maps extra messages to their single text block, for readable diffs.
func f253Msgs(ms []llm.Message) []string {
	out := make([]string, 0, len(ms))
	for _, m := range ms {
		for _, b := range m.Content {
			out = append(out, b.Text)
		}
	}
	return out
}

// TestF253ExtraMessagesIncludesInterrupted is the RED/GREEN case for R307's sixth
// reader.
//
// RED (guard without stInterrupted): the interrupted tool's Extra is dropped.
// GREEN (guard with stInterrupted): it is delivered, exactly as drain() and
// drainSynthetic() already deliver that tool's RESULT.
//
// The stCompleted case is in the same test on purpose: it proves the fixture can
// produce a non-empty answer, so a zero on the stInterrupted case is the reader's
// decision and not a broken fixture.
func TestF253ExtraMessagesIncludesInterrupted(t *testing.T) {
	guidance := llm.UserText("STANDING GUIDANCE FROM THE SKILL TOOL")

	completed := f253Tracked("c1", stCompleted, guidance)
	interrupted := f253Tracked("c2", stInterrupted, guidance)

	e := f253ExtraExec(completed, interrupted)
	got := f253Msgs(e.extraMessages())

	if len(got) != 2 {
		t.Fatalf("extraMessages() returned %d message(s) %v, want 2: the stCompleted tool's Extra AND "+
			"the stInterrupted tool's — results()/drain() already report an interrupted tool's result, "+
			"so its Extra is delivered in the same breath (R307: this was the ONLY status reader with no "+
			"reason recorded for excluding stInterrupted)", len(got), got)
	}
	// Order is tool arrival order, so the completed tool's Extra must come first.
	if got[0] != "STANDING GUIDANCE FROM THE SKILL TOOL" || got[1] != got[0] {
		t.Fatalf("extra messages not in tool arrival order: %v", got)
	}
}

// TestF253SettleInterruptedStillClearsExtra pins the reason the fix is a no-op
// TODAY: settleInterrupted() clears extra before setting stInterrupted, so the
// real production path yields nothing for either implementation. If a future change
// drops that `t.extra = nil`, this test fails and the coupling becomes visible
// instead of silently eating Extra messages (which is exactly why the guard above
// now includes stInterrupted).
func TestF253SettleInterruptedStillClearsExtra(t *testing.T) {
	tr := f253Tracked("c1", stExecuting, llm.UserText("STANDING GUIDANCE FROM THE SKILL TOOL"))
	e := f253ExtraExec(tr)

	e.settleInterrupted(tr)

	e.mu.Lock()
	st, extra, res := tr.status, tr.extra, tr.result
	e.mu.Unlock()

	if st != stInterrupted {
		t.Fatalf("status=%v, want stInterrupted", st)
	}
	if extra != nil {
		t.Fatalf("settleInterrupted left extra=%v: if this is now intentional, extraMessages() MUST keep "+
			"delivering it (it does, since F253) — but the coupling this test documents is gone", f253Msgs(extra))
	}
	if res.ToolUseID != "c1" {
		t.Fatalf("settleInterrupted did not record the interrupted result block: %+v", res)
	}
}

// TestF253InterruptedIsStillNotPendingOrExecuting locks the four scenarios' ④:
// including stInterrupted in extraMessages must not make the tool look alive. Both
// readers below exclude it BY DESIGN (see their comments), and a reader that
// suddenly counted it would make finish() burn its interrupt grace on a tool that
// can never produce anything.
func TestF253InterruptedIsStillNotPendingOrExecuting(t *testing.T) {
	e := f253ExtraExec(f253Tracked("c1", stInterrupted, llm.UserText("g")))
	if e.pending() {
		t.Fatal("pending() reported true for a stInterrupted tool: finish() would wait on work that will never happen")
	}
	if e.stillExecuting() {
		t.Fatal("stillExecuting() reported true for a stInterrupted tool: it is not running")
	}
	// The result is still reported (the invariant this status exists to keep).
	results := e.results()
	if len(results) != 1 || results[0].ToolUseID != "c1" {
		t.Fatalf("results()=%+v, want the interrupted tool's own result", results)
	}
}
