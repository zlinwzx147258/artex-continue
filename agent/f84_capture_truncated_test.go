package agent

import (
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/norma/llm"
)

// TestF84ApprovalHistoryReportsPreTrim pins the R49-confirmed defect: approvalHistory
// pre-trims to 24 entries *before* WithTrace sees them, and WithTrace only sets its
// own cut flag when IT overflows that same window. A prior slice that is already
// exactly 24 long therefore never overflows, so context_truncated stayed false and
// an approver was shown 24 entries as if they were the whole history.
func TestF84ApprovalHistoryReportsPreTrim(t *testing.T) {
	mk := func(n int) []llm.Message {
		msgs := make([]llm.Message, 0, n)
		for range n {
			msgs = append(msgs, llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock("m")}})
		}
		return msgs
	}

	// Exactly 24 usable blocks: nothing was dropped, so no false positive.
	entries, cut := approvalHistory(mk(24))
	if len(entries) != 24 || cut {
		t.Fatalf("24 entries: got len=%d cut=%v, want 24/false", len(entries), cut)
	}

	// 25 usable blocks: one was dropped and that must be reported.
	entries, cut = approvalHistory(mk(25))
	if len(entries) != 24 || !cut {
		t.Fatalf("25 entries: got len=%d cut=%v, want 24/true (context_truncated 丢失)", len(entries), cut)
	}

	// Thinking blocks are not usable context, so they must not turn 24 real
	// entries into a false "truncated".
	withThink := append(mk(24), llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockThinking, Thinking: "x"}}})
	if entries, cut = approvalHistory(withThink); len(entries) != 24 || cut {
		t.Fatalf("24 entries + thinking: got len=%d cut=%v, want 24/false", len(entries), cut)
	}
}

// TestF84TraceContextTruncatedReachesAudit is the end-to-end half: the flag must
// actually reach the trace that stamps ContextTruncated on every audit row,
// because that flag is what the approval UI reads.
func TestF84TraceContextTruncatedReachesAudit(t *testing.T) {
	prior := make([]db.InterceptContextEntry, 24)
	for i := range prior {
		prior[i] = db.InterceptContextEntry{Kind: "text", Text: "t"}
	}
	// Without the pre-trim signal a 24-entry prior leaves the flag false — the
	// defect, asserted here so the signal below is provably doing something.
	_, plain := intercept.WithTrace(t.Context(), "u", prior)
	t.Cleanup(plain.Finish)
	if plain.ContextTruncated() {
		t.Fatalf("前提不成立：24 条 prior 本不该触发 WithTrace 自身的 overflow cut")
	}

	// With the signal the same prior is correctly reported as a tail.
	_, marked := intercept.WithTrace(t.Context(), "u", prior)
	marked.MarkContextTruncated()
	t.Cleanup(marked.Finish)
	if !marked.ContextTruncated() {
		t.Fatalf("MarkContextTruncated 未传导到 ContextTruncated，审批人仍会把 24 条当完整历史")
	}
}
