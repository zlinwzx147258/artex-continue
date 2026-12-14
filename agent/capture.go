package agent

import (
	"context"
	"fmt"
	"log"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
	"github.com/Autumn-27/artex/sidequestion"
	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
)

// captureRun drives one agent turn-to-completion over Session.Prompt and emits a
// coalesced ActivityRecord per execution step (tool_use / tool_result / text /
// thinking / result). It is shared by every LLM agent in the system (worker,
// planner, …) so their execution is visible instead of a black box — the old
// agentcore.Run discarded every event. The emitted records carry only
// Kind/Tool/ToolUseID/IsError/Summary/Detail; the caller's emit fills in
// IntentID/Worker. Returns the final assistant text + terminal error.
//
// KindText/KindThinking arrive as streaming deltas (one event per fragment); a
// contiguous run is coalesced into a single record so the trace shows whole
// messages, not dozens of fragments.
func captureRun(ctx context.Context, opts agentcore.Options, input string, emit func(db.Activity)) (string, harness.TerminalReason, error) {
	s := agentcore.NewSession(opts)
	defer s.Close() // release the session's background-task manager (temp dir + processes)
	return captureRunSession(ctx, s, input, emit)
}

// captureRunSession is captureRun over an existing session, so a caller can run
// multiple prompts on the SAME conversation (e.g. a settlement round that reuses
// the worker's accumulated context after the main run hit max_turns).
func captureRunSession(ctx context.Context, s *agentcore.Session, input string, emit func(db.Activity)) (string, harness.TerminalReason, error) {
	prior, priorCut := approvalHistory(s.Messages())
	ctx, auditTrace := intercept.WithTrace(ctx, input, prior)
	if priorCut {
		// The tail we handed over is not the whole history; tell the trace so every
		// audit row for this run carries context_truncated instead of presenting
		// the retained 24 entries as complete (see approvalHistory).
		auditTrace.MarkContextTruncated()
	}
	defer auditTrace.Finish()
	var reason harness.TerminalReason
	rec := func(r db.Activity) {
		if r.Kind == "text" || r.Kind == "tool_result" {
			auditTrace.Append(db.InterceptContextEntry{Kind: r.Kind, Tool: r.Tool, ToolUseID: r.ToolUseID, Text: r.Detail, IsError: r.IsError})
		}
		if emit != nil {
			emit(r)
		}
	}
	toolNames := map[string]string{} // tool_use id -> name, to label results

	// F248②/R275: settle-observation tally for this run. Pure counting — see
	// f239_observe.go. Gated on a WORKER session id so planner/mainagent/chat runs
	// (which have no settlement-based finding adjudication) never enter the ledger.
	// `var st *f239Tally` stays nil for them, and every observe* helper is nil-safe.
	var settleTally *f239Tally
	settleExp, settleTracked := int64(0), false
	if id, ok := f239ExpFromSessionID(s.SessionID()); ok {
		settleExp, settleTracked = id, true
		settleTally = &f239Tally{}
	}

	var tbuf strings.Builder
	var tkind string
	flush := func() {
		if tbuf.Len() == 0 {
			return
		}
		s := strings.TrimSpace(tbuf.String())
		k := tkind
		tbuf.Reset()
		tkind = ""
		if s != "" {
			rec(db.Activity{Kind: k, Summary: firstLine(s, 200), Detail: s})
		}
	}
	addDelta := func(kind, text string) {
		if text == "" {
			return
		}
		if tkind != "" && tkind != kind {
			flush()
		}
		tkind = kind
		tbuf.WriteString(text)
	}
	lastTool := &runTrace{startedAt: time.Now()}
	var lastUsage *llm.Usage

	var finalText string
	var rerr error
	for ev, err := range s.Prompt(ctx, input) {
		if err != nil {
			flush()
			if ctx.Err() != nil { // engine/user cancellation, not a provider failure
				sum, detail := terminalText(ctx, &harness.Terminal{Reason: reason, Err: ctx.Err()}, lastTool)
				rec(activityWithUsage(db.Activity{Kind: "result", Summary: firstLine(sum, 400), Detail: detail}, lastUsage))
				return finalText, reason, ctx.Err()
			}
			rec(activityWithUsage(db.Activity{Kind: "result", IsError: true, Summary: "执行出错: " + err.Error(), Detail: err.Error()}, lastUsage))
			return finalText, reason, err
		}
		switch ev.Kind {
		case harness.KindToolUse:
			if ev.ToolUse == nil {
				continue
			}
			flush()
			toolNames[ev.ToolUse.ID] = ev.ToolUse.Name
			in := string(ev.ToolUse.Input)
			lastTool.start(ev.ToolUse.ID, ev.ToolUse.Name, in)
			auditTrace.Start(ev.ToolUse.ID, ev.ToolUse.Name, ev.ToolUse.Input)
			settleTally.observeToolUse(ev.ToolUse.Name)
			rec(db.Activity{Kind: "tool_use", Tool: ev.ToolUse.Name, ToolUseID: ev.ToolUse.ID,
				Summary: ev.ToolUse.Name + " " + firstLine(in, 200), Detail: in})
		case harness.KindToolResult:
			if ev.ToolResult == nil {
				continue
			}
			flush()
			out := blocksText(ev.ToolResult.Content)
			lastTool.done(ev.ToolResult.ToolUseID)
			auditTrace.Complete(ev.ToolResult.ToolUseID, out, ev.ToolResult.IsError)
			settleTally.observeToolResult(toolNames[ev.ToolResult.ToolUseID], ev.ToolResult.IsError, out)
			rec(db.Activity{Kind: "tool_result", Tool: toolNames[ev.ToolResult.ToolUseID], ToolUseID: ev.ToolResult.ToolUseID,
				IsError: ev.ToolResult.IsError, Summary: firstLine(out, 200), Detail: out})
		case harness.KindText:
			addDelta("text", ev.Text)
		case harness.KindThinking:
			addDelta("thinking", ev.Text)
		case harness.KindUsage:
			// live cumulative token usage (per model turn). Emitted as a non-rendered
			// "usage" activity carrying only the token fields; the UI uses the latest
			// one for a running session's live token count. Don't flush() here — the
			// buffered final-answer text must stay for the KindResult de-dup.
			if ev.Usage != nil {
				u := *ev.Usage
				lastUsage = &u
				rec(db.Activity{Kind: "usage",
					InputTokens: &u.InputTokens, OutputTokens: &u.OutputTokens,
					CacheReadTokens: &u.CacheReadTokens, CacheWriteTokens: &u.CacheWriteTokens})
			}
		case harness.KindResult:
			if ev.Terminal != nil {
				if ev.Terminal.Reason != harness.ReasonAbortedStreaming {
					sidequestion.Finish(ctx, ev.Terminal.Messages)
				}
				finalText = ev.Terminal.Text
				reason = ev.Terminal.Reason
				// the buffered tail text usually equals Terminal.Text (final answer);
				// drop it to avoid a duplicate record, the result row carries it.
				if tkind == "text" && strings.TrimSpace(tbuf.String()) == strings.TrimSpace(ev.Terminal.Text) {
					tbuf.Reset()
					tkind = ""
				}
				flush() // flush any trailing thinking / non-final text
				sum, detail := ev.Terminal.Text, ev.Terminal.Text
				if sum == "" || ev.Terminal.Reason == harness.ReasonAbortedTools || ev.Terminal.Reason == harness.ReasonAbortedStreaming {
					sum, detail = terminalText(ctx, ev.Terminal, lastTool)
				}
				u := ev.Terminal.Usage // cumulative token usage for this session
				rec(db.Activity{Kind: "result", IsError: ev.Terminal.Err != nil,
					Summary: firstLine(sum, 400), Detail: detail,
					InputTokens: &u.InputTokens, OutputTokens: &u.OutputTokens,
					CacheReadTokens: &u.CacheReadTokens, CacheWriteTokens: &u.CacheWriteTokens})
				if ev.Terminal.Err != nil {
					rerr = ev.Terminal.Err
				}
				// F248②/R275: fold this run's settle observation in ONCE, at the point
				// the terminal reason is final. Observation only: the return values are
				// log strings, and nothing here can alter reason/rerr/finalText.
				if settleTracked {
					line, summary, warn := f239Default.observeRun(f239Run{
						expID: settleExp, intentID: f239IntentFromSessionID(s.SessionID()),
						reason: ev.Terminal.Reason,
					}, settleTally)
					if line != "" {
						log.Printf("[settle][f239] %s", line)
					}
					if summary != "" {
						log.Printf("[settle][f239] %s", summary)
					}
					if warn != "" {
						log.Printf("[settle][f239][WARN] %s", warn)
					}
				}
			}
		}
	}
	flush() // safety: any unflushed text if the stream ended without KindResult
	return finalText, reason, rerr
}

func activityWithUsage(activity db.Activity, usage *llm.Usage) db.Activity {
	if usage == nil {
		return activity
	}
	u := *usage
	activity.InputTokens = &u.InputTokens
	activity.OutputTokens = &u.OutputTokens
	activity.CacheReadTokens = &u.CacheReadTokens
	activity.CacheWriteTokens = &u.CacheWriteTokens
	return activity
}

// blocksText concatenates the text of a tool-result's content blocks.
//
// Non-text blocks contribute a short placeholder instead of vanishing. This
// string is not only a model-facing detail: it is what the activity record's
// Detail, the approval history and the audit trace are built from. The Read
// tool returns image files as an image block, so a silent skip here means an
// approver reviewing "what did the agent pull off the target host" sees an
// apparently empty result after a screenshot was read — an audit gap on the
// approval path itself, not just a cosmetic one.
//
// A text-only result is byte-identical to the previous behaviour: the
// placeholder only ever appears when a non-text block is present.
func blocksText(blocks []llm.ContentBlock) string {
	var b strings.Builder
	for _, bl := range blocks {
		if bl.Type == llm.BlockText && bl.Text != "" {
			if b.Len() > 0 {
				b.WriteByte('\n')
			}
			b.WriteString(bl.Text)
			continue
		}
		note := blockNote(bl)
		if note == "" {
			continue
		}
		if b.Len() > 0 {
			b.WriteByte('\n')
		}
		b.WriteString(note)
	}
	return b.String()
}

// blockNote describes a non-text block without exposing its payload, or "" for
// blocks with nothing worth reporting.
//
// The image marker matches tool.blockPlaceholder's format so an operator sees
// the same text wherever a result is flattened for human review; the payload is
// never included, because Data is base64 that can run to several megabytes.
// Thinking/tool_use blocks are deliberately not described: a tool result does
// not carry them, and inventing a marker for them would change the output of
// existing text-only results.
func blockNote(bl llm.ContentBlock) string {
	switch bl.Type {
	case llm.BlockImage:
		mt := bl.MediaType
		if mt == "" {
			mt = "image"
		}
		return fmt.Sprintf("[image %s %d bytes]", mt, base64DecodedLen(bl.Data))
	case llm.BlockToolResult:
		// Nested results recurse, so an image two levels down is still noted.
		return blocksText(bl.Content)
	}
	return ""
}

// base64DecodedLen reports a base64 payload's decoded size without allocating a
// decoded copy of it: 3 bytes per 4 base64 chars, less the padding. Callers run
// this on every audit entry, so it must stay allocation-free.
func base64DecodedLen(data string) int {
	n := len(data) / 4 * 3
	switch {
	case strings.HasSuffix(data, "=="):
		n -= 2
	case strings.HasSuffix(data, "="):
		n--
	}
	if n < 0 {
		return 0
	}
	return n
}

// firstLine returns a single-line, rune-capped preview for the summary column.
func firstLine(s string, max int) string {
	s = strings.TrimSpace(s)
	if before, _, found := strings.Cut(s, "\n"); found {
		s = before
	}
	if utf8.RuneCountInString(s) > max {
		s = string([]rune(s)[:max]) + "…"
	}
	return s
}

// Preserve the recorded session's visible messages, excluding thinking blocks.
// This is audit context; the judge receives only bounded, paired execution
// evidence selected from it, never assistant prose or thinking blocks.
//
// perf: only the TAIL can survive — intercept.WithTrace keeps at most
// contextLimit (24) entries, dropping the oldest. Materializing the whole
// history (a resumed worker session can carry many MB of tool output, and
// blocksText rebuilds each tool result as a fresh string) just to discard
// nearly all of it was pure allocation + GC pressure on every prompt. Walk
// messages newest-first, stop as soon as 24 entries are collected, then flip
// back to chronological order so the retained order is unchanged.
//
// The bool return says the pre-trim dropped entries. Without it the drop was
// invisible downstream: WithTrace only sets its own `cut` when IT overflows the
// 24-entry window, and a prior slice that is already exactly 24 long never
// overflows — so `context_truncated` stayed false and the approval record showed
// 24 entries as if they were the whole history. Signalling the drop up-front lets
// the caller mark the context truncated on the very first audit row.
func approvalHistory(messages []llm.Message) ([]db.InterceptContextEntry, bool) {
	const keep = 24 // == intercept contextLimit (intercept/ is not ours to change)
	var tail []db.InterceptContextEntry
	dropped := false
	for i := len(messages) - 1; i >= 0; i-- {
		message := messages[i]
		for j := len(message.Content) - 1; j >= 0; j-- {
			block := message.Content[j]
			entry := db.InterceptContextEntry{Kind: string(message.Role)}
			switch block.Type {
			case llm.BlockText:
				entry.Text = block.Text
			case llm.BlockToolUse:
				entry.Kind, entry.Tool, entry.ToolUseID, entry.Text = "tool_use", block.Name, block.ID, string(block.Input)
			case llm.BlockToolResult:
				entry.Kind, entry.ToolUseID, entry.Text, entry.IsError = "tool_result", block.ToolUseID, blocksText(block.Content), block.IsError
			case llm.BlockImage:
				// An image on its own message reaches the audit trail as its
				// placeholder. Taking the default branch instead would let a
				// screenshot the agent read leave no trace in the approval
				// context — the one record a reviewer has to judge the run by.
				entry.Text = blockNote(block)
			default:
				// Thinking blocks are withheld from audit context (see the doc
				// comment above), and every other type is already handled —
				// BlockImage must never land here. Anything genuinely unknown is
				// dropped rather than guessed at.
				continue
			}
			if len(tail) == keep {
				// One more usable block exists beyond the retained window. Stop
				// materializing (that is the whole point of the newest-first walk)
				// but remember the drop: it is exactly the fact that used to be lost.
				dropped = true
				break
			}
			tail = append(tail, entry) // newest-first
		}
		if dropped {
			break
		}
	}
	// reverse into chronological order (matches the previous forward walk).
	for i, j := 0, len(tail)-1; i < j; i, j = i+1, j-1 {
		tail[i], tail[j] = tail[j], tail[i]
	}
	return tail, dropped
}
