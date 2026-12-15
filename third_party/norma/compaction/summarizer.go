package compaction

import (
	"context"
	"fmt"
	"log"
	"os"
	"regexp"
	"strings"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// Summary generation constants (== claude-code).
const (
	compactMaxOutputTokens = 20000                                                   // COMPACT_MAX_OUTPUT_TOKENS
	maxPTLRetries          = 3                                                       // MAX_PTL_RETRIES
	maxStreamingRetries    = 2                                                       // MAX_COMPACT_STREAMING_RETRIES
	ptlRetryMarker         = "[earlier conversation truncated for compaction retry]" // PTL_RETRY_MARKER
)

// summarySystemPrompt is the summarizer's fallback system prompt (== claude-code
// streamCompactSummary fallback path) when no parent session prefix is attached.
// Thinking is disabled and no tools are offered; the no-tools guardrails live in
// the user prompt (§7).
const summarySystemPrompt = "You are a helpful AI assistant tasked with summarizing conversations."

// SummaryPrefix carries the parent session's prompt prefix so AutoCompact's
// summarization call can reuse the exact cached Tools + System + SystemReminder
// prefix instead of starting cold (F405).
type SummaryPrefix struct {
	System          []string
	DynamicBoundary int
	Tools           []llm.ToolSchema
	SystemReminder  string
}

type summaryPrefixKey struct{}

// WithSummaryPrefix attaches the parent session's prompt prefix to ctx so
// ProviderSummarizer forks the cached prefix when summarizing (F405). Passing an
// empty prefix (neither System nor Tools) is a no-op and keeps standalone mode.
func WithSummaryPrefix(ctx context.Context, p SummaryPrefix) context.Context {
	if len(p.System) == 0 && len(p.Tools) == 0 {
		return ctx
	}
	cp := SummaryPrefix{
		DynamicBoundary: p.DynamicBoundary,
		SystemReminder:  p.SystemReminder,
	}
	if len(p.System) > 0 {
		cp.System = append([]string(nil), p.System...)
	}
	if len(p.Tools) > 0 {
		cp.Tools = append([]llm.ToolSchema(nil), p.Tools...)
	}
	return context.WithValue(ctx, summaryPrefixKey{}, cp)
}

// SummaryPrefixFrom returns the parent SummaryPrefix attached to ctx, if any.
func SummaryPrefixFrom(ctx context.Context) (SummaryPrefix, bool) {
	if ctx == nil {
		return SummaryPrefix{}, false
	}
	p, ok := ctx.Value(summaryPrefixKey{}).(SummaryPrefix)
	if !ok || (len(p.System) == 0 && len(p.Tools) == 0) {
		return SummaryPrefix{}, false
	}
	return p, true
}

// F222 (R230) · the in-session compaction budget.
//
// Two compaction paths exist and only one was ever bounded:
//
//	background compactor  (agent/compaction.go, worker label "compactor")
//	    → its own maxDur (agent/compaction.go:629) + per-block timeout
//	    → production: 268 calls, 0 above 121s, max 120.2s. The cap works exactly.
//	in-session compaction (this file, via agentcore.go:268 →
//	    query.go:490 Compactor.Pre(l.ctx, …), worker label "worker")
//	    → NOTHING. l.ctx carries no per-call deadline; MaxDuration only feeds
//	      toolCtx and the turn boundary.
//	    → production: 23 calls above 121s, max 706.6s.
//
// The knob is a plain env read, matching F212's reasoning: this is an operational
// limit on a request path, not user configuration, and a bad value must be
// revertible by a restart rather than by editing config.json.
const inlineCompactTimeoutEnv = "ARTEX_INLINE_COMPACT_TIMEOUT"

// defaultInlineCompactTimeout is the TOTAL budget for one Summarizer call — every
// streaming retry and every PTL round shares it.
//
// Why a total budget and not a per-attempt one: the retry stack multiplies.
// maxPTLRetries(3)+1 outer rounds × maxStreamingRetries(2) inner attempts = up to
// 8 provider calls, and each of those can run the provider's own 20-dial
// establishment loop (profile 3: 20 × 30s ≈ 645s measured as 706.6s). A
// per-attempt cap of 180s would allow 8 × 180s = 24 minutes of one session turn.
// A single shared budget makes the ceiling a real ceiling.
//
// Why 180s rather than F212's 120s: the background compactor's blocks are small,
// bounded slices of a graph, while an in-session summary replays a long
// conversation head. 180s = 1.5× production's p99 for successful worker calls
// (119.2s), so the normal distribution is untouched, and the pathological tail
// (121s…706s, 23 calls) is cut. The 60s above 120s is deliberate slack so a
// summary that legitimately needs ~2 minutes still completes instead of being
// re-run from scratch every turn.
const defaultInlineCompactTimeout = 180 * time.Second

// InlineCompactTimeout returns the total budget from
// ARTEX_INLINE_COMPACT_TIMEOUT:
//   - unset          → 180s (ON by default: the unbounded behaviour is the defect)
//   - "0"/negative   → 0, budget OFF (documented revert path)
//   - unparseable    → 180s + a log line (a typo must not silently unbind it)
func InlineCompactTimeout() time.Duration {
	raw := strings.TrimSpace(os.Getenv(inlineCompactTimeoutEnv))
	if raw == "" {
		return defaultInlineCompactTimeout
	}
	d, err := time.ParseDuration(raw)
	if err != nil {
		log.Printf("[compaction] ignore invalid %s=%q (%v) — using default %v",
			inlineCompactTimeoutEnv, raw, err, defaultInlineCompactTimeout)
		return defaultInlineCompactTimeout
	}
	if d <= 0 {
		log.Printf("[compaction] inline compaction budget DISABLED by %s=%q", inlineCompactTimeoutEnv, raw)
		return 0
	}
	return d
}

// SummaryTimeoutError reports that the in-session compaction budget expired.
//
// It is a distinct type (not a bare fmt.Errorf) because autoCompact must tell a
// budget expiry from a malformed-request failure: the former says "the provider
// is slow right now" and must NOT increment the permanent breaker, while the
// latter is genuine evidence that summarization cannot work.
type SummaryTimeoutError struct {
	Budget time.Duration
	Err    error
}

func (e *SummaryTimeoutError) Error() string {
	if e == nil {
		return "compaction: inline summary timed out"
	}
	return fmt.Sprintf("compaction: inline summary exceeded its total budget %v (%s); "+
		"messages are preserved and the turn proceeds without a digest",
		e.Budget, inlineCompactTimeoutEnv)
}

// Unwrap exposes the cause for diagnostics only. The cause is context.DeadlineExceeded,
// whose text matches neither IsOverflow nor IsPermanentRequestError, so a timeout can
// never be re-read as a prompt-too-long or a malformed request.
func (e *SummaryTimeoutError) Unwrap() error { return e.Err }

// Timeout satisfies the conventional net-style timeout interface.
func (e *SummaryTimeoutError) Timeout() bool { return true }

// inlineCompactTimeoutErr turns budget exhaustion into a reported, logged error.
func inlineCompactTimeoutErr(ctx context.Context, budget time.Duration, lastErr error) error {
	if ctx.Err() == context.DeadlineExceeded {
		log.Printf("[compaction] inline compaction hit its total budget %v (%s) — "+
			"session continues un-compacted, history unchanged",
			budget, inlineCompactTimeoutEnv)
		if lastErr != nil {
			log.Printf("[compaction] last summary attempt error: %v", lastErr)
		}
		return &SummaryTimeoutError{Budget: budget, Err: ctx.Err()}
	}
	// Parent cancellation (pause / shutdown / caller cancel) must stay
	// IDENTIFIABLE: callers and existing tests assert errors.Is(err,
	// context.Canceled). Wrap with %w rather than replacing it, and add no text
	// that could be read as prompt-too-long or a malformed request.
	log.Printf("[compaction] inline compaction cancelled by its parent context (%s)",
		inlineCompactTimeoutEnv)
	return fmt.Errorf("compaction: inline summary cancelled by its parent context: %w", ctx.Err())
}

// ProviderSummarizer builds a Summarizer backed by an llm.Provider. It replays
// the real conversation messages (not a rendered text transcript) followed by the
// summary-request user message, with thinking disabled and output capped at
// min(20000, maxOutputTokens). It retries transient stream failures
// (MAX_COMPACT_STREAMING_RETRIES) and, if the summary request itself overflows,
// drops the oldest API-round groups and retries (MAX_PTL_RETRIES).
//
// F222 (R230): every retry above shares ONE total budget, applied here rather
// than per attempt. The arithmetic is why: maxPTLRetries(3) outer rounds ×
// maxStreamingRetries(2) inner attempts = up to 8 provider calls, and each of
// those can itself run the provider's 20-dial establishment loop. With no budget
// that product is unbounded — production's in-session compaction path measured
// 706.6s against a 120s background-compactor cap that never applied here. A
// per-attempt deadline would not fix it (8 × 180s = 24min); the budget must span
// the whole Summarizer call so a slow provider cannot multiply.
//
// On expiry the summarizer fails fast and the caller degrades: AutoCompact
// returns the ORIGINAL messages unchanged (no boundary, no message loss) and the
// session continues un-compacted. See compaction.go's autoCompact for the
// failure path, and ARTEX_INLINE_COMPACT_TIMEOUT for the knob.
func ProviderSummarizer(p llm.Provider, maxOutputTokens int, nonStreaming bool) Summarizer {
	maxOut := compactMaxOutputTokens
	if maxOutputTokens > 0 && maxOutputTokens < maxOut {
		maxOut = maxOutputTokens
	}
	return func(ctx context.Context, msgs []llm.Message) (string, error) {
		budget := InlineCompactTimeout()
		if budget > 0 {
			var cancel context.CancelFunc
			ctx, cancel = context.WithTimeout(ctx, budget)
			defer cancel()
		}
		work := pairForReplay(msgs)
		prefix, hasPrefix := SummaryPrefixFrom(ctx)
		var lastErr error
		for attempt := 0; attempt <= maxPTLRetries; attempt++ {
			// The budget is shared across rounds, so a PTL retry cannot restart it.
			// Checked before each round: a provider that already burned the budget
			// must not get one more call just because the previous one overflowed.
			if ctx.Err() != nil {
				return "", inlineCompactTimeoutErr(ctx, budget, lastErr)
			}
			// Include the parent's leading SystemReminder only on attempt 0 when work
			// still begins at the live working-set prefix (exact KV cache match).
			raw, err := streamSummary(ctx, p, maxOut, work, nonStreaming, prefix, hasPrefix, attempt == 0)
			if err == nil {
				return formatCompactSummary(raw), nil
			}
			if ctx.Err() != nil {
				return "", inlineCompactTimeoutErr(ctx, budget, err)
			}
			if !IsOverflow(err) {
				return "", err
			}
			lastErr = err
			truncated, ok := truncateHeadForPTLRetry(work)
			if !ok {
				break
			}
			work = truncated
		}
		return "", lastErr
	}
}

// streamSummary issues one summary request (head + summary-request message),
// retrying transient (non-overflow) stream failures. Overflow is returned
// immediately so the caller can truncate and retry at a coarser granularity.
func streamSummary(ctx context.Context, p llm.Provider, maxOut int, head []llm.Message, nonStreaming bool, prefix SummaryPrefix, hasPrefix, includeReminder bool) (string, error) {
	extra := 1
	if hasPrefix && includeReminder && prefix.SystemReminder != "" {
		extra++
	}
	reqMsgs := make([]llm.Message, 0, len(head)+extra)
	if hasPrefix && includeReminder && prefix.SystemReminder != "" {
		reqMsgs = append(reqMsgs, llm.UserText(prefix.SystemReminder))
	}
	reqMsgs = append(reqMsgs, head...)
	reqMsgs = append(reqMsgs, llm.UserText(compactPrompt))
	req := llm.CompletionRequest{
		System:    []string{summarySystemPrompt},
		Messages:  reqMsgs,
		MaxTokens: maxOut,
		Thinking:  "disabled",
	}
	if hasPrefix {
		// F405: Fork the parent session's exact System + DynamicBoundary + Tools
		// so the summarization call shares the cached KV prefix (~97-99% hit rate).
		// noToolsPreamble/noToolsTrailer instruct the model to reply with text only.
		req.System = prefix.System
		req.DynamicBoundary = prefix.DynamicBoundary
		req.Tools = prefix.Tools
	}
	var lastErr error
	// thinkingCleared tracks the one allowed "stop asserting the thinking mode"
	// fallback (F192 (b)): a model that REQUIRES adaptive thinking rejects
	// thinking.type="disabled" outright, and clearing the override makes the
	// adapter omit the field so the provider applies its own default.
	thinkingCleared := false
	// F201 (R164 缺口①/②): "cleared" now means BOTH the thinking type and the
	// reasoning effort are suppressed at the adapter. Clearing only req.Thinking
	// left the profile's own thinking_type/reasoning_effort in the body, so the
	// retry was byte-identical and burned a call before poisoning the block for 6h.
	useFallback := func() {
		req.Thinking = ""
		req.OmitThinking = true
		req.OmitReasoningEffort = true
	}
	for range maxStreamingRetries {
		if ctx.Err() != nil {
			return "", ctx.Err()
		}
		var text string
		var callErr error
		if nonStreaming {
			msg, _, _, err := p.Complete(ctx, req)
			text, callErr = msg.Text(), err
		} else {
			acc := llm.NewAccumulator()
			for ev, err := range p.Stream(ctx, req) {
				if err != nil {
					callErr = err
					break
				}
				acc.Add(ev)
			}
			if callErr == nil {
				text = acc.Message().Text()
			}
		}
		if callErr == nil {
			// Defensive guard: if a forked-prefix call with Tools produced only
			// tool calls and zero text despite noToolsPreamble, retry once without
			// Tools so summarization still completes cleanly.
			if strings.TrimSpace(text) == "" && len(req.Tools) > 0 {
				req.Tools = nil
				continue
			}
			return text, nil
		}
		if IsOverflow(callErr) {
			return "", callErr // PTL — let the caller truncate, don't burn streaming retries
		}
		if llm.IsPermanentRequestError(callErr) {
			// F192 (b): if the thinking mode itself is what the provider refused,
			// retry ONCE with the override cleared — omitting the field is a
			// genuinely different request, so this is not a resend.
			if !thinkingCleared && llm.IsThinkingModeRejected(callErr) {
				thinkingCleared = true
				useFallback()
				continue
			}
			// F192: a malformed/incompatible request (e.g. status 400 "requires
			// adaptive thinking") will be rejected identically on resend. Retrying
			// it only burns quota: production logged 321 such failures in 36
			// minutes for byte-identical requests. Surface it once, unwrapped.
			return "", callErr
		}
		lastErr = callErr // transient — retry
	}
	return "", lastErr
}

// pairForReplay drops dangling tool_use / tool_result blocks so the replayed head
// is a valid request (the working-set boundary may split a tool_use from its
// result). Mirrors claude-code's ensureToolResultPairing intent (drop, not
// synthesize — summarization only needs the surrounding text). Messages left
// empty are removed.
func pairForReplay(msgs []llm.Message) []llm.Message {
	useIDs := map[string]bool{}
	resIDs := map[string]bool{}
	for _, m := range msgs {
		for _, b := range m.Content {
			switch b.Type {
			case llm.BlockToolUse:
				useIDs[b.ID] = true
			case llm.BlockToolResult:
				resIDs[b.ToolUseID] = true
			}
		}
	}
	out := make([]llm.Message, 0, len(msgs))
	for _, m := range msgs {
		nc := make([]llm.ContentBlock, 0, len(m.Content))
		for _, b := range m.Content {
			switch b.Type {
			case llm.BlockToolUse:
				if !resIDs[b.ID] {
					continue
				}
			case llm.BlockToolResult:
				if !useIDs[b.ToolUseID] {
					continue
				}
			}
			nc = append(nc, b)
		}
		if len(nc) > 0 {
			out = append(out, llm.Message{Role: m.Role, Content: nc, HarnessInjected: m.HarnessInjected})
		}
	}
	return out
}

// truncateHeadForPTLRetry drops the oldest API-round groups when the summary
// request itself overflows (== claude-code truncateHeadForPTLRetry, 20% fallback
// branch — Norma cannot read a precise token gap from the provider error). It
// strips a leading retry marker, groups by API round, drops floor(20%) of the
// oldest groups (≥1, keeping ≥1), and re-prepends the marker if the result would
// start with an assistant message (the API requires a user-first message).
func truncateHeadForPTLRetry(msgs []llm.Message) ([]llm.Message, bool) {
	input := msgs
	if len(input) > 0 && isPTLMarker(input[0]) {
		input = input[1:]
	}
	groups := groupByAPIRound(input)
	if len(groups) < 2 {
		return nil, false
	}
	dropCount := len(groups) / 5 // floor(len * 0.2)
	dropCount = max(dropCount, 1)
	dropCount = min(dropCount, len(groups)-1)
	var sliced []llm.Message
	for _, g := range groups[dropCount:] {
		sliced = append(sliced, g...)
	}
	if len(sliced) == 0 {
		return nil, false
	}
	if sliced[0].Role == llm.RoleAssistant {
		sliced = append([]llm.Message{llm.UserText(ptlRetryMarker)}, sliced...)
	}
	return sliced, true
}

func isPTLMarker(m llm.Message) bool {
	return m.Role == llm.RoleUser && len(m.Content) == 1 &&
		m.Content[0].Type == llm.BlockText && m.Content[0].Text == ptlRetryMarker
}

// groupByAPIRound partitions messages into one group per API round-trip: a new
// group begins at each assistant message. Mirrors claude-code
// groupMessagesByApiRound (Norma has one assistant message per round, so role
// boundaries == message-id boundaries). Group 0 holds any leading preamble.
func groupByAPIRound(msgs []llm.Message) [][]llm.Message {
	var groups [][]llm.Message
	var cur []llm.Message
	for _, m := range msgs {
		if m.Role == llm.RoleAssistant && len(cur) > 0 {
			groups = append(groups, cur)
			cur = nil
		}
		cur = append(cur, m)
	}
	if len(cur) > 0 {
		groups = append(groups, cur)
	}
	return groups
}

var (
	analysisRe = regexp.MustCompile(`(?s)<analysis>.*?</analysis>`)
	summaryRe  = regexp.MustCompile(`(?s)<summary>(.*?)</summary>`)
	blankRe    = regexp.MustCompile(`\n{2,}`)
)

// formatCompactSummary post-processes the model's raw output (== claude-code
// formatCompactSummary): strip the <analysis> scratchpad, unwrap <summary> into a
// "Summary:" header, and collapse blank-line runs.
func formatCompactSummary(raw string) string {
	s := analysisRe.ReplaceAllString(raw, "")
	if m := summaryRe.FindStringSubmatch(s); m != nil {
		s = "Summary:\n" + strings.TrimSpace(m[1])
	}
	s = blankRe.ReplaceAllString(s, "\n\n")
	return strings.TrimSpace(s)
}

// compactPrompt is the full summary-request user message:
// NO_TOOLS_PREAMBLE + BASE_COMPACT_PROMPT + NO_TOOLS_TRAILER (§7).
var compactPrompt = noToolsPreamble + baseCompactPrompt + noToolsTrailer

// noToolsPreamble == claude-code NO_TOOLS_PREAMBLE (prompt.ts:19-26).
const noToolsPreamble = `CRITICAL: Respond with TEXT ONLY. Do NOT call any tools.

- Do NOT use Read, Bash, Grep, Glob, Edit, Write, or ANY other tool.
- You already have all the context you need in the conversation above.
- Tool calls will be REJECTED and will waste your only turn — you will fail the task.
- Your entire response must be plain text: an <analysis> block followed by a <summary> block.

`

// noToolsTrailer == claude-code NO_TOOLS_TRAILER (prompt.ts:269-272).
const noToolsTrailer = `

REMINDER: Do NOT call any tools. Respond with plain text only — an <analysis> block followed by a <summary> block. Tool calls will be rejected and you will fail the task.`

// baseCompactPrompt == claude-code BASE_COMPACT_PROMPT (prompt.ts:61-143), verbatim
// (including the DETAILED_ANALYSIS_INSTRUCTION_BASE it interpolates and the source
// trailing spaces on the "All user messages:" and "...in your response. " lines).
const baseCompactPrompt = `Your task is to create a detailed summary of the conversation so far, paying close attention to the user's explicit requests and your previous actions.
This summary should be thorough in capturing technical details, code patterns, and architectural decisions that would be essential for continuing development work without losing context.

Before providing your final summary, wrap your analysis in <analysis> tags to organize your thoughts and ensure you've covered all necessary points. In your analysis process:

1. Chronologically analyze each message and section of the conversation. For each section thoroughly identify:
   - The user's explicit requests and intents
   - Your approach to addressing the user's requests
   - Key decisions, technical concepts and code patterns
   - Specific details like:
     - file names
     - full code snippets
     - function signatures
     - file edits
   - Errors that you ran into and how you fixed them
   - Pay special attention to specific user feedback that you received, especially if the user told you to do something differently.
2. Double-check for technical accuracy and completeness, addressing each required element thoroughly.

Your summary should include the following sections:

1. Primary Request and Intent: Capture all of the user's explicit requests and intents in detail
2. Key Technical Concepts: List all important technical concepts, technologies, and frameworks discussed.
3. Files and Code Sections: Enumerate specific files and code sections examined, modified, or created. Pay special attention to the most recent messages and include full code snippets where applicable and include a summary of why this file read or edit is important.
4. Errors and fixes: List all errors that you ran into, and how you fixed them. Pay special attention to specific user feedback that you received, especially if the user told you to do something differently.
5. Problem Solving: Document problems solved and any ongoing troubleshooting efforts.
6. All user messages: List ALL user messages that are not tool results. These are critical for understanding the users' feedback and changing intent.
7. Pending Tasks: Outline any pending tasks that you have explicitly been asked to work on.
8. Current Work: Describe in detail precisely what was being worked on immediately before this summary request, paying special attention to the most recent messages from both user and assistant. Include file names and code snippets where applicable.
9. Optional Next Step: List the next step that you will take that is related to the most recent work you were doing. IMPORTANT: ensure that this step is DIRECTLY in line with the user's most recent explicit requests, and the task you were working on immediately before this summary request. If your last task was concluded, then only list next steps if they are explicitly in line with the users request. Do not start on tangential requests or really old requests that were already completed without confirming with the user first.
                       If there is a next step, include direct quotes from the most recent conversation showing exactly what task you were working on and where you left off. This should be verbatim to ensure there's no drift in task interpretation.

Here's an example of how your output should be structured:

<example>
<analysis>
[Your thought process, ensuring all points are covered thoroughly and accurately]
</analysis>

<summary>
1. Primary Request and Intent:
   [Detailed description]

2. Key Technical Concepts:
   - [Concept 1]
   - [Concept 2]
   - [...]

3. Files and Code Sections:
   - [File Name 1]
      - [Summary of why this file is important]
      - [Summary of the changes made to this file, if any]
      - [Important Code Snippet]
   - [File Name 2]
      - [Important Code Snippet]
   - [...]

4. Errors and fixes:
    - [Detailed description of error 1]:
      - [How you fixed the error]
      - [User feedback on the error if any]
    - [...]

5. Problem Solving:
   [Description of solved problems and ongoing troubleshooting]

6. All user messages:
    - [Detailed non tool use user message]
    - [...]

7. Pending Tasks:
   - [Task 1]
   - [Task 2]
   - [...]

8. Current Work:
   [Precise description of current work]

9. Optional Next Step:
   [Optional Next step to take]

</summary>
</example>

Please provide your summary based on the conversation so far, following this structure and ensuring precision and thoroughness in your response.

There may be additional summarization instructions provided in the included context. If so, remember to follow these instructions when creating the above summary. Examples of instructions include:
<example>
## Compact Instructions
When summarizing the conversation focus on typescript code changes and also remember the mistakes you made and how you fixed them.
</example>

<example>
# Summary instructions
When you are using compact - please focus on test output and code changes. Include file reads verbatim.
</example>`
