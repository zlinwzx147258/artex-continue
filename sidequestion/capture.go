// Package sidequestion captures immutable main-agent checkpoints. It never owns
// an agent session or a tool executor.
package sidequestion

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"regexp"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
)

type Parent struct {
	ConversationID int64 `json:"conversation_id,omitempty"`
	TaskID         int64 `json:"task_id,omitempty"`
	ExplorationID  int64 `json:"exploration_id,omitempty"`
	IntentID       int64 `json:"intent_id,omitempty"`
}

// RowParent reduces a parent to the single identity that a
// side_question_sessions row may carry, mirroring side_question_sessions_check:
// either the conversation identity alone, or task_id together with
// exploration_id — never both.
//
// audit/R112: agent.attachSideCapture stamps a task id onto a conversation's
// parent for task-attributed trigger runs (a task-owned conversation runs
// through the chat path), so a parent can carry BOTH identities. The writer used
// to store those raw values and every insert violated the CHECK, which silently
// lost the conversation's checkpoint. The conversation identity is the one kept
// because it is what the HTTP routes address and what the user sees; the task id
// survives inside the snapshot JSON. Key and db.SaveSideSnapshot both go through
// here so they cannot disagree about a row's identity again.
func (p Parent) RowParent() Parent {
	if p.ConversationID > 0 {
		p.TaskID, p.ExplorationID, p.IntentID = 0, 0, 0
	}
	return p
}

// Key returns the identity of the side-question session this parent owns. It is
// taken from RowParent so the key always names the row the database will write
// (a mismatch would leave the key addressing a session that does not exist).
func (p Parent) Key() string {
	p = p.RowParent()
	if p.ConversationID > 0 {
		return fmt.Sprintf("conv-%d", p.ConversationID)
	}
	if p.IntentID > 0 {
		return fmt.Sprintf("task-%d-exp-%d-worker-i%d", p.TaskID, p.ExplorationID, p.IntentID)
	}
	return fmt.Sprintf("task-%d-exp-%d-main", p.TaskID, p.ExplorationID)
}

// runSeq is the highest RunID handed out in this process. Consumers pick the
// newest snapshot by comparing (RunID, Version) lexicographically, so RunID must
// never go backwards.
var runSeq atomic.Int64

// nextRunID returns a strictly increasing run id.
//
// audit: this used to be a bare time.Now().UnixNano(). A wall-clock step backwards
// (NTP correction, VM snapshot resume) or two captures inside the same nanosecond
// then produced a RunID that was not greater than the previous run's, so the newer
// snapshot was discarded as stale and the side-question context silently stopped
// updating. Clamping to last+1 keeps the ordering the consumers depend on while
// still tracking the clock in the normal case.
func nextRunID() int64 {
	for {
		last := runSeq.Load()
		next := time.Now().UnixNano()
		if next <= last {
			next = last + 1
		}
		if runSeq.CompareAndSwap(last, next) {
			return next
		}
	}
}

// Model contains only configuration identity, never credentials or proxy URLs.
type Model struct {
	ProfileID    int64  `json:"profile_id"`
	Name         string `json:"name"`
	Format       string `json:"format"`
	Model        string `json:"model"`
	Identity     string `json:"identity"`
	Streaming    bool   `json:"streaming"`
	WindowTokens int    `json:"window_tokens"`
}

type Snapshot struct {
	Parent     Parent                `json:"parent"`
	RunID      int64                 `json:"run_id"`
	Version    int64                 `json:"version"`
	CapturedAt time.Time             `json:"captured_at"`
	Model      Model                 `json:"model"`
	Request    llm.CompletionRequest `json:"request"`
}

func CloneRequest(req llm.CompletionRequest) (llm.CompletionRequest, error) {
	b, err := json.Marshal(req)
	if err != nil {
		return llm.CompletionRequest{}, err
	}
	var out llm.CompletionRequest
	err = json.Unmarshal(b, &out)
	return out, err
}

type Publisher func(Snapshot)
type publisherKey struct{}
type captureKey struct{}
type attemptKey struct{}

func WithPublisher(ctx context.Context, publish Publisher) context.Context {
	return context.WithValue(ctx, publisherKey{}, publish)
}

type Capture struct {
	mu        sync.Mutex
	parent    Parent
	runID     int64
	version   int64
	publish   Publisher
	last      *Snapshot
	projected bool
}

// MarkProjected records that the attached session uses a projected ContextView
// (such as noa) rather than raw llm.MessagesForAPI history. Finish preserves the
// already-captured projected prefix instead of overwriting it with un-projected
// Terminal.Messages.
func MarkProjected(ctx context.Context) {
	if c, _ := ctx.Value(captureKey{}).(*Capture); c != nil {
		c.mu.Lock()
		c.projected = true
		c.mu.Unlock()
	}
}

// Attach uses QueryDeps rather than a global provider hook so compaction and
// other auxiliary completions cannot replace the main conversation checkpoint.
func Attach(ctx context.Context, parent Parent, deps harness.QueryDeps, provider llm.Provider) (context.Context, harness.QueryDeps) {
	publish, _ := ctx.Value(publisherKey{}).(Publisher)
	if publish == nil {
		return ctx, deps
	}
	c := &Capture{parent: parent, runID: nextRunID(), publish: publish}
	stream, complete := deps.CallModel, deps.CallModelSync
	if stream == nil {
		stream = provider.Stream
	}
	if complete == nil {
		complete = provider.Complete
	}
	deps.CallModel = func(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
		return stream(context.WithValue(ctx, attemptKey{}, c), req)
	}
	deps.CallModelSync = func(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		return complete(context.WithValue(ctx, attemptKey{}, c), req)
	}
	return context.WithValue(ctx, captureKey{}, c), deps
}

func (c *Capture) save(req llm.CompletionRequest, model Model) {
	copy, err := CloneRequest(req)
	if err != nil {
		return
	} // Observability must not break the main run.
	c.mu.Lock()
	c.version++
	s := Snapshot{Parent: c.parent, RunID: c.runID, Version: c.version, CapturedAt: time.Now().UTC(), Model: model, Request: copy}
	c.last = &s
	c.mu.Unlock()
	c.publish(s)
}

var noaRefTagRE = regexp.MustCompile(`<noa-ref\s+id="m\d{5}"[^>]*/>`)

func blocksHaveNoaRefTag(blocks []llm.ContentBlock) bool {
	for _, b := range blocks {
		if b.Type == llm.BlockText && noaRefTagRE.MatchString(b.Text) {
			return true
		}
		if len(b.Content) > 0 && blocksHaveNoaRefTag(b.Content) {
			return true
		}
	}
	return false
}

func messagesEqual(a, b llm.Message) bool {
	if a.Role != b.Role || len(a.Content) != len(b.Content) {
		return false
	}
	ba, errA := json.Marshal(a)
	bb, errB := json.Marshal(b)
	if errA != nil || errB != nil {
		return false
	}
	return bytes.Equal(ba, bb)
}

// isProjectedSnapshot reports whether captured already carries a ContextView
// projection (e.g. noa ref tags or compressed/rewritten earlier turns) that
// would be corrupted if overwritten by raw llm.MessagesForAPI(Terminal.Messages).
func isProjectedSnapshot(captured, rawAPI []llm.Message) bool {
	body := captured
	if len(body) > 0 && strings.HasPrefix(body[0].Text(), "<system-reminder>") {
		body = body[1:]
	}
	if len(body) == 0 {
		return false
	}
	for _, m := range body {
		if blocksHaveNoaRefTag(m.Content) {
			return true
		}
	}
	checkLen := len(body)
	if body[checkLen-1].Role == llm.RoleAssistant {
		checkLen--
	}
	if checkLen == 0 {
		return false
	}
	if len(rawAPI) < checkLen {
		return true
	}
	for i := 0; i < checkLen; i++ {
		if !messagesEqual(body[i], rawAPI[i]) {
			return true
		}
	}
	return false
}

func hasToolResultIDs(msgs []llm.Message, want map[string]bool) bool {
	for _, m := range msgs {
		for _, b := range m.Content {
			if b.Type == llm.BlockToolResult && want[b.ToolUseID] {
				return true
			}
		}
	}
	return false
}

// trailingToolExchangeFor returns only the trailing post-call tool exchange
// from rawAPI when tools finished executing after the final model response
// (e.g. max_turns hit after tool execution). Because boundProvider filters
// captured turns through llm.MessagesForAPI, an unanswered assistant tool_use
// was stripped from captured; when rawAPI ends with (assistant tool_use, user
// matching tool_result), we append only that completed trailing pair (or just
// the user tool_result if captured already retained the assistant tool_use),
// preserving 100% of the projected prefix byte-for-byte.
func trailingToolExchangeFor(captured, rawAPI []llm.Message) []llm.Message {
	if len(captured) == 0 || len(rawAPI) == 0 {
		return nil
	}
	tail := rawAPI[len(rawAPI)-1]
	if tail.Role != llm.RoleUser {
		return nil
	}
	// Collect tool_result IDs present in rawAPI's trailing user message.
	tailIDs := map[string]bool{}
	for _, b := range tail.Content {
		if b.Type == llm.BlockToolResult && b.ToolUseID != "" {
			tailIDs[b.ToolUseID] = true
		}
	}
	if len(tailIDs) == 0 {
		return nil
	}
	// Already captured? Do not duplicate.
	if hasToolResultIDs(captured, tailIDs) {
		return nil
	}
	// Case A: captured already ends with the matching assistant tool_use message.
	lastCap := captured[len(captured)-1]
	if lastCap.Role == llm.RoleAssistant {
		for _, u := range lastCap.ToolUses() {
			if tailIDs[u.ID] {
				return []llm.Message{tail}
			}
		}
	}
	// Case B: boundProvider stripped the unanswered assistant tool_use via
	// MessagesForAPI; append the completed (assistant tool_use, user tool_result)
	// pair from rawAPI's tail without modifying any prior projected messages.
	if len(rawAPI) >= 2 {
		prev := rawAPI[len(rawAPI)-2]
		if prev.Role == llm.RoleAssistant {
			for _, u := range prev.ToolUses() {
				if tailIDs[u.ID] {
					return []llm.Message{prev, tail}
				}
			}
		}
	}
	return nil
}

// Finish adds tool results that landed after the final model request. Norma's
// first API message is its host reminder, absent from Terminal.Messages.
// When a projected snapshot (e.g. noa ContextView) was already captured, Finish
// preserves that projected prefix instead of overwriting it with raw
// MessagesForAPI (optionally appending only a post-call trailing tool exchange).
func Finish(ctx context.Context, messages []llm.Message) {
	c, _ := ctx.Value(captureKey{}).(*Capture)
	if c == nil {
		return
	}
	c.mu.Lock()
	s := c.last
	projected := c.projected
	c.mu.Unlock()
	if s == nil {
		return
	}
	apiMessages := llm.MessagesForAPI(messages)
	// audit: Finish is exported and declares no non-empty precondition, but an
	// abnormal terminal (or a caller passing nil) yields no API messages. Writing
	// that through would replace the already-captured request history with just the
	// host-reminder prefix, truncating a snapshot that was already correct —
	// observability would lose exactly the request that failed. Keep c.last as is.
	if len(apiMessages) == 0 {
		return
	}
	if projected || isProjectedSnapshot(s.Request.Messages, apiMessages) {
		if extra := trailingToolExchangeFor(s.Request.Messages, apiMessages); len(extra) > 0 {
			req := s.Request
			req.Messages = append(append([]llm.Message{}, req.Messages...), extra...)
			c.save(req, s.Model)
		}
		return
	}
	req := s.Request
	var prefix []llm.Message
	if len(req.Messages) > 0 && strings.HasPrefix(req.Messages[0].Text(), "<system-reminder>") {
		prefix = append(prefix, req.Messages[0])
	}
	req.Messages = append(prefix, apiMessages...)
	c.save(req, s.Model)
}

type boundProvider struct {
	inner llm.Provider
	model Model
}

// Bind belongs immediately around a concrete provider, inside any routing pool.
func Bind(inner llm.Provider, model Model) llm.Provider { return &boundProvider{inner, model} }

func (p *boundProvider) Stream(ctx context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	return func(yield func(llm.StreamEvent, error) bool) {
		c, _ := ctx.Value(attemptKey{}).(*Capture)
		if c == nil {
			for ev, err := range p.inner.Stream(ctx, req) {
				if !yield(ev, err) {
					return
				}
			}
			return
		}
		c.save(req, p.model)
		acc := llm.NewAccumulator()
		failed := false
		complete := false
		for ev, err := range p.inner.Stream(ctx, req) {
			if err != nil {
				failed = true
			} else {
				acc.Add(ev)
				if ev.Type == llm.SEMessageStop {
					complete = true
				}
			}
			if !yield(ev, err) {
				return
			}
		}
		if !failed && complete && ctx.Err() == nil {
			msg := acc.Message()
			req.Messages = llm.MessagesForAPI(append(append([]llm.Message{}, req.Messages...), msg))
			c.save(req, p.model)
		}
	}
}

func (p *boundProvider) Complete(ctx context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	c, _ := ctx.Value(attemptKey{}).(*Capture)
	if c != nil {
		c.save(req, p.model)
	}
	msg, stop, usage, err := p.inner.Complete(ctx, req)
	if c != nil && err == nil && ctx.Err() == nil {
		req.Messages = llm.MessagesForAPI(append(append([]llm.Message{}, req.Messages...), msg))
		c.save(req, p.model)
	}
	return msg, stop, usage, err
}
