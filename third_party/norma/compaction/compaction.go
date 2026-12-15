// Package compaction keeps a conversation within a model's context window using
// three mechanisms aligned 1:1 with claude-code (see docs/COMPACTION-SPEC-3.md):
//
//   - MicroCompact — clear stale COMPACTABLE tool-result bodies (non-destructive:
//     the result can be re-read). Keeps the most recent N compactable results and
//     clears the rest.
//   - AutoCompact  — summarize the working head behind a compact boundary at the
//     token threshold (or predictively). Non-destructive: the full history is
//     retained in the message array; only messages after the last boundary are
//     sent to the model (llm.MessagesForAPI).
//   - Reactive     — on a prompt-too-long (413) error, force one AutoCompact and
//     retry. It reuses AutoCompact; it is not a separate algorithm.
//
// Snip and Context-Collapse are intentionally absent: snip's removal decision can
// only come from a model tool / user command (no automatic trigger), and
// context-collapse is disabled by default in claude-code. Thresholds are derived
// from the model's context window (minus a summary reservation and a buffer),
// with a predictive pre-request check. Token counts prefer the previous model
// response's input_tokens and otherwise fall back to a 4/3-scaled per-block
// length estimate.
package compaction

import (
	"context"
	"errors"
	"sort"
	"strings"
	"time"

	"github.com/Autumn-27/norma/llm"
)

// Summarizer condenses messages into a digest. Injected so the host controls
// which model summarizes (and so tests can mock).
type Summarizer func(ctx context.Context, msgs []llm.Message) (string, error)

// Config tunes the compactor.
type Config struct {
	// ContextWindow is the model's total context window in tokens (default 200000).
	ContextWindow int
	// MaxOutputTokens is the model's max output capability; the summary reservation
	// is min(MaxOutputTokens, 20000) (default 8000).
	MaxOutputTokens int
	// KeepRecent is the number of recent messages AutoCompact always preserves as
	// the un-summarized tail (default 8). MicroCompact uses its own microKeepRecent.
	KeepRecent int
	// CacheIdleTTL is how long the prompt cache must sit idle before MicroCompact
	// clears stale tool results while below the emergency ceiling (default 5m,
	// matching Claude Code's time-based microcompact gate; F405). Negative
	// disables idle-triggered MicroCompact so only emergency relief runs.
	CacheIdleTTL time.Duration
	// PinnedContext, when non-empty, is appended verbatim to the post-boundary
	// continuation summary produced by AutoCompact (F409). This lets hosts keep
	// per-worker intent mandates out of the shared static SystemPrompt for
	// cross-worker KV prefix cache sharing while still guaranteeing that
	// compaction can never summarize away the worker's core assignment.
	PinnedContext string
}

func (c *Config) defaults() {
	if c.ContextWindow == 0 {
		c.ContextWindow = 200000
	}
	if c.MaxOutputTokens == 0 {
		c.MaxOutputTokens = 8000
	}
	if c.KeepRecent == 0 {
		c.KeepRecent = 8
	}
}

// compactableTools — tools whose results MicroCompact may clear. Mirrors
// claude-code COMPACTABLE_TOOLS (file read, shell, grep/glob, web, edit/write);
// deliberately excludes LS/MultiEdit/NotebookEdit.
var compactableTools = map[string]bool{
	"Read": true, "Bash": true, "Grep": true, "Glob": true,
	"WebFetch": true, "WebSearch": true, "Edit": true, "Write": true,
}

const (
	microClearedMessage         = "[Old tool result content cleared]" // == claude-code TIME_BASED_MC_CLEARED_MESSAGE
	microKeepRecent             = 5                                   // == claude-code KEEP_RECENT (compactable results kept)
	toolResultGrowthGuess       = 15000                               // == claude-code TOOL_RESULT_GROWTH_ESTIMATE
	maxAutoCompactFails         = 3                                   // == claude-code MAX_CONSECUTIVE_AUTOCOMPACT_FAILURES
	defaultCacheIdleTTL         = 5 * time.Minute                     // F405: time-based microcompact idle gate
	emergencyMicroWindowPct     = 85                                  // F405: emergency ceiling relief (% of effectiveWindow)
	microEmergencyCooldownTurns = microKeepRecent                     // F405: hot turns skipped between emergency batch clears
)

// Compactor applies the strategy. Construct with New.
type Compactor struct {
	cfg       Config
	summarize Summarizer
	failures  int
	tripped   bool
	// skippedUntil suppresses AutoCompact until this instant after a budget
	// expiry (F222/R230). Zero means no cooldown is active. Kept separate from
	// the permanent breaker on purpose: a slow provider is a temporary condition.
	skippedUntil time.Time

	// F405 prefix-cache preservation state:
	//   - lastAPICallAt tracks when the previous model turn ran so MicroCompact
	//     stays dormant while the prompt cache is hot (< CacheIdleTTL).
	//   - microCooldownTurns prevents per-turn sliding-window thrash after an
	//     emergency batch clear near the context ceiling.
	//   - summaryPrefix holds the parent session's System/DynamicBoundary/Tools/
	//     SystemReminder so AutoCompact forks the cached prefix instead of
	//     starting cold.
	nowFn              func() time.Time
	lastAPICallAt      time.Time
	microCooldownTurns int
	summaryPrefix      SummaryPrefix
	hasSummaryPrefix   bool
}

// New builds a Compactor. summarize may be nil to disable AutoCompact.
func New(cfg Config, summarize Summarizer) *Compactor {
	cfg.defaults()
	return &Compactor{cfg: cfg, summarize: summarize}
}

// --- threshold math ---

// reservedForSummary is min(model max output, 20000). MaxOutputTokens stands in
// for the model's output capability; 0 (unset) reserves the full 20000.
func (c *Compactor) reservedForSummary() int {
	r := c.cfg.MaxOutputTokens
	if r > 20000 || r == 0 {
		r = 20000
	}
	return r
}
func (c *Compactor) effectiveWindow() int { return c.cfg.ContextWindow - c.reservedForSummary() }

// buffer tiers off the EFFECTIVE window (== claude-code getAutocompactBufferTokens).
func (c *Compactor) buffer() int {
	switch ew := c.effectiveWindow(); {
	case ew >= 800000:
		return 50000
	case ew >= 400000:
		return 30000
	default:
		return 13000
	}
}
func (c *Compactor) now() time.Time {
	if c.nowFn != nil {
		return c.nowFn()
	}
	return time.Now()
}

func (c *Compactor) cacheIdleTTL() time.Duration {
	if c.cfg.CacheIdleTTL < 0 {
		return 0
	}
	if c.cfg.CacheIdleTTL == 0 {
		return defaultCacheIdleTTL
	}
	return c.cfg.CacheIdleTTL
}

// RecordAPICall records when the previous model API call completed, feeding the
// F405 prompt-cache idle gate for MicroCompact.
func (c *Compactor) RecordAPICall(at time.Time) {
	if !at.IsZero() {
		c.lastAPICallAt = at
	}
}

// SetSummaryPrefix supplies the parent session's System, DynamicBoundary,
// Tools, and SystemReminder so AutoCompact's summarization call can fork the
// exact cached prompt prefix instead of starting cold (F405).
func (c *Compactor) SetSummaryPrefix(system []string, dynamicBoundary int, tools []llm.ToolSchema, systemReminder string) {
	var sysCopy []string
	if len(system) > 0 {
		sysCopy = append([]string(nil), system...)
	}
	var toolsCopy []llm.ToolSchema
	if len(tools) > 0 {
		toolsCopy = append([]llm.ToolSchema(nil), tools...)
	}
	c.summaryPrefix = SummaryPrefix{
		System:          sysCopy,
		DynamicBoundary: dynamicBoundary,
		Tools:           toolsCopy,
		SystemReminder:  systemReminder,
	}
	c.hasSummaryPrefix = len(sysCopy) > 0 || len(toolsCopy) > 0
}

func (c *Compactor) autoThreshold() int  { return c.effectiveWindow() - c.buffer() }
func (c *Compactor) microThreshold() int { return c.effectiveWindow() * 6 / 10 }

// emergencyMicroThreshold returns the high-water ceiling (85% of effectiveWindow,
// clamped to autoThreshold when autoThreshold is lower yet still above
// microThreshold) at which MicroCompact is permitted to perform a chunked batch
// clear even on a warm cache to avoid immediate AutoCompact / overflow (F405).
func (c *Compactor) emergencyMicroThreshold() int {
	em := c.effectiveWindow() * emergencyMicroWindowPct / 100
	if auto := c.autoThreshold(); auto < em && auto > c.microThreshold() {
		em = auto
	}
	return em
}

// maxTurnGrowth == claude-code estimateMaxTurnGrowth: min(maxOutput,20000)+15000,
// scaled on smaller effective windows (<180K) so predictiveOver does not fire
// prematurely at ~51% (64K) or ~75% (128K) when ample headroom remains (F405).
func (c *Compactor) maxTurnGrowth() int {
	g := c.reservedForSummary() + toolResultGrowthGuess
	if ew := c.effectiveWindow(); ew > 0 && ew < 180000 {
		if cap := ew * 12 / 100; g > cap {
			g = cap
		}
	}
	return g
}
func (c *Compactor) predictiveOver(tok int) bool {
	return tok+c.maxTurnGrowth() > c.effectiveWindow()
}

// count returns the token count of the API view (post-boundary). When
// lastInputTokens > 0 (the total token size the previous model response
// reported), it is preferred over local estimation — mirroring claude-code's
// tokenCountWithEstimation. After a working-set mutation, callers pass 0 to force
// a fresh per-block estimate.
func (c *Compactor) count(msgs []llm.Message, lastInputTokens int) int {
	if lastInputTokens > 0 {
		return lastInputTokens
	}
	return EstimateTokens(llm.MessagesForAPI(msgs)) * 4 / 3
}

// EstimateTokens approximates the token footprint of messages (~4 chars/token),
// counting each block by type (text, thinking text, tool_use name+input, and
// nested tool_result content). Mirrors claude-code roughTokenCountEstimation
// (without the 4/3 scale, which count applies).
func EstimateTokens(msgs []llm.Message) int {
	chars := 0
	for _, m := range msgs {
		for _, b := range m.Content {
			chars += blockChars(b)
		}
	}
	return chars / 4
}

// imageTokenCost is a conservative upper bound on what one image block costs a
// model, in tokens. It is NOT a flat 1600 any more (R100): 1600 sat exactly on
// Anthropic's STANDARD-tier ceiling, so a pre-4.7 model never exceeded it — but
// the high-resolution tier (Claude 4.7+) does not resize a 1568x1568 image and
// bills it 3136 tokens, a 2x under-count on a model tier this SDK can already be
// pointed at. The bound now comes from llm.ImageVisualTokenUpperBound, derived
// from the providers' published rules and shared with the other estimation sites
// so they cannot drift apart by value.
//
// blockChars returns characters (EstimateTokens divides by 4), and an image's
// char cost is NOT its base64 length — that is ~1.4 chars per token, so using it
// would overstate an image ~1000x and trip compaction constantly.
//
// Erring high is deliberate: too high only compacts earlier than needed, while
// too low lets the request overflow the context window. Charging every image the
// ceiling does cost earlier compaction on image-heavy sessions — a standard-tier
// 1024x1024 image really costs 1296, and 1600 four-image turns is where the
// difference starts to show — but a charge that is wrong only in the safe
// direction is the point of a bound.
var imageTokenCost = llm.ImageVisualTokenUpperBound()

// blockChars is the per-block character footprint. An image block has no text
// to measure, so it is charged the fixed token-equivalent cost above: leaving it
// at zero would make compaction blind to images and fire too late.
func blockChars(b llm.ContentBlock) int {
	switch b.Type {
	case llm.BlockText:
		return len(b.Text)
	case llm.BlockThinking:
		return len(b.Thinking)
	case llm.BlockToolUse:
		return len(b.Name) + len(b.Input)
	case llm.BlockToolResult:
		n := 0
		for _, cb := range b.Content {
			n += blockChars(cb)
		}
		return n
	case llm.BlockImage:
		return imageTokenCost * 4
	default:
		return len(b.Text)
	}
}

// Pre conditions the history before a model request: MicroCompact to clear stale
// tool results, then AutoCompact at the threshold (or predictively). Both are
// non-destructive. lastInputTokens is the previous response's total token size
// (0 if none yet), used as the initial gate count.
func (c *Compactor) Pre(ctx context.Context, msgs []llm.Message, lastInputTokens int) []llm.Message {
	if c.cfg.ContextWindow <= 0 {
		return msgs
	}
	now := c.now()
	ttl := c.cacheIdleTTL()
	cacheCold := ttl > 0 && !c.lastAPICallAt.IsZero() && now.Sub(c.lastAPICallAt) >= ttl
	defer func() {
		// Record the turn timestamp so consecutive hot turns stay below CacheIdleTTL
		// even when Pre is called directly without harness.Query.
		c.lastAPICallAt = c.now()
	}()

	tok := c.count(msgs, lastInputTokens)
	if tok <= c.microThreshold() {
		if c.microCooldownTurns > 0 {
			c.microCooldownTurns--
		}
		return msgs
	}
	// F405: On Turn 1 / Resume Turn 1 (lastInputTokens <= 0), do not inflate
	// EstimateTokens by 4/3 when deciding whether to run MicroCompact; wait for
	// real prompt_tokens unless genuinely over threshold.
	microTok := tok
	if lastInputTokens <= 0 {
		microTok = EstimateTokens(llm.MessagesForAPI(msgs))
	}
	// F405: Idle-gated + chunked emergency MicroCompact.
	//   (a) Cache is already cold (idle >= CacheIdleTTL) and microTok >= microThreshold; OR
	//   (b) Emergency ceiling relief (microTok >= emergencyMicroThreshold) outside hot cooldown.
	runIdleMicro := cacheCold && microTok >= c.microThreshold()
	runEmergencyMicro := microTok >= c.emergencyMicroThreshold() && c.microCooldownTurns == 0
	if runIdleMicro || runEmergencyMicro {
		// MicroCompact: clear old COMPACTABLE tool results (non-destructive). Only
		// re-estimate when it actually changed the array; otherwise the gate count
		// (which prefers the accurate last-response size) still holds.
		if out, changed := c.microCompact(msgs); changed {
			msgs = out
			tok = c.count(msgs, 0)
			if runEmergencyMicro && !runIdleMicro {
				// Stamp batch cooldown so subsequent hot turns stay 100% cache-identical
				// instead of sliding 1 tool result per turn.
				c.microCooldownTurns = microEmergencyCooldownTurns
			}
		}
	} else if c.microCooldownTurns > 0 {
		c.microCooldownTurns--
	}
	// AutoCompact: at the threshold, or predictively if the next turn would overflow.
	if tok >= c.autoThreshold() || c.predictiveOver(tok) {
		if out, ok := c.autoCompact(ctx, msgs, tok, "auto"); ok {
			msgs = out
			c.microCooldownTurns = 0
		}
	}
	return msgs
}

// Reactive force-compacts after a prompt-too-long error by running one
// AutoCompact (mirrors claude-code tryReactiveCompact, which only summarizes —
// no micro/collapse/snip cascade). Returns whether the API view shrank.
func (c *Compactor) Reactive(ctx context.Context, msgs []llm.Message) ([]llm.Message, bool) {
	before := c.count(msgs, 0)
	if out, ok := c.autoCompact(ctx, msgs, before, "reactive"); ok {
		return out, c.count(out, 0) < before
	}
	return msgs, false
}

// IsOverflow is the method form (satisfies the harness Compactor interface).
func (c *Compactor) IsOverflow(err error) bool { return IsOverflow(err) }

// IsOverflow reports whether err is a context-length / prompt-too-long failure.
//
// The wording half is a substring test on the BODY: "too long" / "context length"
// / "maximum context" are claims about what the error says, and a summary request
// that failed because the head did not fit will say so in any of those forms.
//
// The status half is NOT a substring (F215/R200④). `strings.Contains(s, "status
// 413")` had the same two defects the llm layer's caliber was built to remove:
//   - no digit boundary: "status 41301" (a 4-digit gateway/business code) matched,
//     so an unrelated error was treated as prompt-too-long;
//   - no position: a 429/500 whose body QUOTED an upstream "status 413" matched,
//     and IsOverflow's callers react by force-compacting once and retrying — a
//     full summarization call spent on a rate limit, with the real error masked.
//
// A prompt-too-long that arrives as a genuine 413 is still detected: HTTPStatus
// reads this error's own status with the same `status (\d{3})\b` caliber used by
// llm.ClassifyForbidden and llmpool.statusRe.
func IsOverflow(err error) bool {
	if err == nil {
		return false
	}
	s := strings.ToLower(err.Error())
	if strings.Contains(s, "too long") || strings.Contains(s, "context length") ||
		strings.Contains(s, "context_length") || strings.Contains(s, "maximum context") {
		return true
	}
	return llm.HTTPStatus(err) == 413
}

// --- working-set geometry ---

// workingBounds returns [start, tailStart): start is just after the last
// boundary marker (0 if none); tailStart is where the preserved recent tail
// begins. Messages in [start, tailStart) are eligible for summary.
func (c *Compactor) workingBounds(msgs []llm.Message) (start, tailStart int) {
	start = llm.LastBoundaryIndex(msgs) + 1
	tailStart = max(lastNNonMarkerStart(msgs, c.cfg.KeepRecent), start)
	return
}

func lastNNonMarkerStart(msgs []llm.Message, keep int) int {
	count, i := 0, len(msgs)
	for i > 0 && count < keep {
		i--
		if !llm.IsBoundaryMarker(msgs[i]) {
			count++
		}
	}
	return i
}

// --- MicroCompact: keep the most recent N compactable results, clear the rest ---

// microCompact clears the bodies of all COMPACTABLE tool results except the most
// recent microKeepRecent, returning the (possibly new) message slice and whether
// anything changed. It is non-destructive: a cleared result can be re-read.
//
// Cleared results KEEP their image blocks (see clearedBody): a Read of a picture
// is compactable, so clearing it wholesale would make the pixels vanish from the
// request while the user still believes the model was shown the picture — R65
// measured 12 images in, 5 out. Text is what MicroCompact exists to shed, and an
// image's text footprint is a fixed cost rather than a body; the pixels are also
// the one part of a result that cannot be shrunk by re-reading it later.
func (c *Compactor) microCompact(msgs []llm.Message) ([]llm.Message, bool) {
	// Collect compactable tool_use ids in encounter order.
	var ids []string
	for _, m := range msgs {
		for _, b := range m.Content {
			if b.Type == llm.BlockToolUse && compactableTools[b.Name] {
				ids = append(ids, b.ID)
			}
		}
	}
	if len(ids) <= microKeepRecent {
		return msgs, false // nothing old enough to clear
	}
	clearSet := make(map[string]bool, len(ids)-microKeepRecent)
	for _, id := range ids[:len(ids)-microKeepRecent] {
		clearSet[id] = true
	}
	changed := false
	out := append([]llm.Message(nil), msgs...)
	for i := range out {
		var nc []llm.ContentBlock
		for j, b := range out[i].Content {
			if b.Type == llm.BlockToolResult && clearSet[b.ToolUseID] {
				repl, ok := clearedBody(b.Content)
				if !ok {
					continue
				}
				if nc == nil {
					nc = append([]llm.ContentBlock(nil), out[i].Content...)
				}
				nc[j].Content = repl
				changed = true
			}
		}
		if nc != nil {
			out[i].Content = nc
		}
	}
	if !changed {
		return msgs, false
	}
	return out, true
}

func isCleared(blocks []llm.ContentBlock) bool {
	return len(blocks) == 1 && blocks[0].Type == llm.BlockText && blocks[0].Text == microClearedMessage
}

// clearedBody returns the replacement content for a stale tool result and
// whether it actually changed anything.
//
// Text-only results collapse to the marker, exactly as before. A result holding
// an image instead becomes the marker plus THAT image: the pixels are the only
// part the model cannot obtain again from the text we are dropping, and the user
// asked for them explicitly (the upload path / Read call). Everything else —
// captions, file listings, stdout — is still shed, so the saving is real for the
// bulky part.
//
// The image is kept IN PLACE inside the same tool_result block rather than
// hoisted into a separate message: the three adapters each have a working
// carrier for a tool result's image (Anthropic nests it in tool_result.content,
// Chat re-attaches it as a synthetic user message, Responses merges it into the
// same user item), and only that shape keeps the tool_use/tool_result pairing
// intact for PairToolBlocks.
func clearedBody(blocks []llm.ContentBlock) ([]llm.ContentBlock, bool) {
	if isCleared(blocks) || isClearedWithImages(blocks) {
		return nil, false // already in cleared form; rewriting it would report a change that is not one
	}
	kept := make([]llm.ContentBlock, 0, len(blocks))
	for _, b := range blocks {
		if b.Type == llm.BlockImage {
			kept = append(kept, b)
		}
	}
	if len(kept) == 0 {
		return []llm.ContentBlock{llm.TextBlock(microClearedMessage)}, true
	}
	// Marker first, so the model reads "this is a cleared result" before the
	// pixels, and an adapter that flattens text sees the same prefix as before.
	return append([]llm.ContentBlock{llm.TextBlock(microClearedMessage)}, kept...), true
}

// isClearedWithImages reports whether blocks is already the cleared-with-pixels
// form: the cleared marker followed by nothing but image blocks. MicroCompact runs
// on every turn over the whole history, so this form must be recognised as done —
// otherwise each turn would re-"change" it (the slice is rebuilt but identical),
// and `changed` would claim a compaction that reclaimed nothing.
func isClearedWithImages(blocks []llm.ContentBlock) bool {
	if len(blocks) < 2 || blocks[0].Type != llm.BlockText || blocks[0].Text != microClearedMessage {
		return false
	}
	for _, b := range blocks[1:] {
		if b.Type != llm.BlockImage {
			return false
		}
	}
	return true
}

// --- AutoCompact: non-destructive boundary + summary ---

// summaryCooldown is how long AutoCompact stands down after a budget expiry.
//
// It must be long enough that a stalled provider is not re-hit on every turn
// (each attempt costs the full budget, so a 30s loop would burn 180s per turn and
// never make progress), and short enough that compaction resumes as soon as the
// provider recovers. 60s matches the cooldown agent/compaction.go already uses
// for a failed block fold, so both compaction paths behave the same way.
func (c *Compactor) summaryCooldown() time.Duration { return summaryCooldown }

const summaryCooldown = 60 * time.Second

func (c *Compactor) autoCompact(ctx context.Context, msgs []llm.Message, preTok int, trigger string) ([]llm.Message, bool) {
	if c.summarize == nil || c.tripped {
		return msgs, false
	}
	// F222: cooling down after a budget expiry. Evaluated here (not in Pre) so
	// MicroCompact — which is pure local rewriting and has no provider call to
	// time out — keeps running throughout the cooldown.
	if !c.skippedUntil.IsZero() && time.Now().Before(c.skippedUntil) {
		return msgs, false
	}
	start, tailStart := c.workingBounds(msgs)
	if tailStart <= start {
		return msgs, false
	}
	toSummarize := contentOnly(msgs[start:tailStart])
	if len(toSummarize) == 0 {
		return msgs, false
	}
	// F405: Pass the parent session's System/DynamicBoundary/Tools/SystemReminder
	// via context so ProviderSummarizer forks the live prompt prefix cache instead
	// of starting cold with summarySystemPrompt and Tools: nil.
	if _, ok := SummaryPrefixFrom(ctx); !ok && c.hasSummaryPrefix {
		ctx = WithSummaryPrefix(ctx, c.summaryPrefix)
	}
	summary, err := c.summarize(ctx, toSummarize)
	if err != nil {
		// F222 (R230): a budget expiry must NOT feed the permanent breaker.
		//
		// The breaker (maxAutoCompactFails=3) is a ONE-WAY latch: nothing ever
		// resets c.tripped, so tripping it disables AutoCompact for the rest of
		// the session. That is the right response to a malformed request, which
		// would fail identically forever. It is exactly the WRONG response to a
		// slow provider: the deadline would then convert one transient stall into
		// permanent un-compacted growth, and the session would die of
		// prompt-too-long with its breaker already tripped — the fix causing a
		// worse failure than the defect.
		//
		// Instead: cool down (skip the next few attempts, so a stalled provider is
		// not re-hit every turn) and let the session continue on unchanged history.
		var timeoutErr *SummaryTimeoutError
		if errors.As(err, &timeoutErr) {
			c.skippedUntil = time.Now().Add(c.summaryCooldown())
			return msgs, false
		}
		c.failures++
		if c.failures >= maxAutoCompactFails {
			c.tripped = true
		}
		return msgs, false
	}
	c.failures = 0

	// Skill instructions in the summarized head are lossy in the prose summary, so
	// re-inject the latest invocation of each skill verbatim just after the summary
	// (post-boundary → sent to the model). Retained history keeps the originals; we
	// only re-surface skills that fell behind the new boundary.
	reinjected := reinjectSkills(msgs, tailStart)
	boundary := llm.BoundaryMessage(llm.BoundaryMeta{
		Trigger:            trigger,
		PreTokens:          preTok,
		MessagesSummarized: len(toSummarize),
		ActiveSkills:       skillNames(reinjected),
	})
	summaryBody := compactContinuationPreamble + summary
	if pinned := strings.TrimSpace(c.cfg.PinnedContext); pinned != "" {
		summaryBody += "\n\n--- Pinned Task Mandate (verbatim) ---\n" + pinned
	}
	summaryMsg := llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
		llm.TextBlock(summaryBody),
	}}
	// Retain everything before tailStart (non-destructive); insert the new
	// boundary + summary (+ re-injected skills) just before the preserved recent tail.
	out := make([]llm.Message, 0, len(msgs)+2+len(reinjected))
	out = append(out, msgs[:tailStart]...)
	out = append(out, boundary, summaryMsg)
	out = append(out, reinjected...)
	out = append(out, msgs[tailStart:]...)
	return out, true
}

// compactContinuationPreamble prefixes the inserted summary message, mirroring
// claude-code getCompactUserSummaryMessage. formatCompactSummary already prefixes
// the digest with "Summary:\n".
const compactContinuationPreamble = "This session is being continued from a previous conversation that ran out of context. The conversation is summarized below:\n\n"

// Skill re-injection budget: per-skill and total token caps for verbatim skill
// instructions re-surfaced after a compaction boundary (mirrors claude-code's
// 5K/25K policy). Most-recently-invoked skills win when the total is exceeded.
const (
	maxSkillReinjectTokens      = 5000
	maxSkillReinjectTotalTokens = 25000
)

// skillNames returns the invoked-skill names of the given re-injected messages.
func skillNames(msgs []llm.Message) []string {
	var out []string
	for _, m := range msgs {
		if name, ok := llm.SkillInvocationName(m); ok {
			out = append(out, name)
		}
	}
	return out
}

// reinjectSkills finds the latest invocation of each skill in the history behind
// the new boundary (msgs[:tailStart]) and returns copies to place after the
// summary, newest-first under budget, restored to chronological order. A skill
// whose latest invocation is already in the preserved tail (index >= tailStart)
// is skipped — it is still in the model's view.
func reinjectSkills(msgs []llm.Message, tailStart int) []llm.Message {
	type entry struct {
		msg llm.Message
		idx int
	}
	latest := map[string]*entry{}
	var order []string
	for i, m := range msgs {
		name, ok := llm.SkillInvocationName(m)
		if !ok {
			continue
		}
		if e, seen := latest[name]; seen {
			e.msg, e.idx = m, i
		} else {
			latest[name] = &entry{msg: m, idx: i}
			order = append(order, name)
		}
	}
	if len(latest) == 0 {
		return nil
	}
	// Candidates whose latest invocation fell behind the boundary, newest-first.
	var cands []*entry
	for _, name := range order {
		if e := latest[name]; e.idx < tailStart {
			cands = append(cands, e)
		}
	}
	sort.Slice(cands, func(a, b int) bool { return cands[a].idx > cands[b].idx })

	kept := make([]*entry, 0, len(cands))
	total := 0
	for _, e := range cands {
		m := llm.TruncateSkillMessage(e.msg, maxSkillReinjectTokens*4)
		t := EstimateTokens([]llm.Message{m})
		if total+t > maxSkillReinjectTotalTokens {
			continue // drop this one; a smaller, older skill may still fit
		}
		total += t
		kept = append(kept, &entry{msg: m, idx: e.idx})
	}
	if len(kept) == 0 {
		return nil
	}
	sort.Slice(kept, func(a, b int) bool { return kept[a].idx < kept[b].idx })
	out := make([]llm.Message, 0, len(kept))
	for _, e := range kept {
		out = append(out, e.msg)
	}
	return out
}

func contentOnly(msgs []llm.Message) []llm.Message {
	out := make([]llm.Message, 0, len(msgs))
	for _, m := range msgs {
		if !llm.IsBoundaryMarker(m) {
			out = append(out, m)
		}
	}
	return out
}
