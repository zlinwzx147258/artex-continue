package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"net/http"
	"strings"
)

type openaiProvider struct{ cfg Config }

type oaMessage struct {
	Role string `json:"role"`
	// Content is `any` because a multimodal user turn sends the array shape
	// ([{"type":"text",…},{"type":"image_url",…}]) while a text-only turn keeps
	// sending a plain string: several OpenAI-compatible gateways only accept the
	// legacy string form, so the array is opt-in per message. `any` serializes a
	// string as a string and a slice as an array, so nothing else moves.
	Content          any          `json:"content,omitempty"`
	ReasoningContent string       `json:"reasoning_content,omitempty"`
	ToolCalls        []oaToolCall `json:"tool_calls,omitempty"`
	ToolCallID       string       `json:"tool_call_id,omitempty"`
	// ImageForToolCall marks the synthetic user message that carries a
	// tool_result's images (they cannot ride on the tool message itself). It is
	// never serialized; sanitizeOpenAIMessages uses it to drop that message
	// together with its tool message, so dropping an orphaned tool result can
	// never leave a stranded image turn behind.
	ImageForToolCall string `json:"-"`
}

// oaContentPart is one element of the multimodal `content` array. Which fields
// are set depends on Type. Note the nesting: Chat Completions wraps the data
// URI in an object ({"image_url":{"url":…}}), unlike the Responses API's flat
// string.
type oaContentPart struct {
	Type     string      `json:"type"`
	Text     string      `json:"text,omitempty"`
	ImageURL *oaImageURL `json:"image_url,omitempty"`
}

type oaImageURL struct {
	URL string `json:"url"`
}

// oaImagePart renders a neutral image block as an OpenAI image_url part,
// reporting false for a block the API would reject (unknown media type, no
// data). The caller skips such a block rather than serializing it: a malformed
// data URI makes OpenAI 400 the entire request, so one bad tool result would
// otherwise lose the whole turn. Same defensive skip as toAnthropicContent.
func oaImagePart(b ContentBlock) (oaContentPart, bool) {
	if b.Type != BlockImage || b.Data == "" || !IsValidImageMediaType(b.MediaType) {
		return oaContentPart{}, false
	}
	return oaContentPart{
		Type:     "image_url",
		ImageURL: &oaImageURL{URL: "data:" + string(b.MediaType) + ";base64," + b.Data},
	}, true
}

// imageParts collects the serializable image blocks of a block list, skipping
// malformed ones (same rule as oaImagePart). Returns nil when there is none, so
// the caller can keep the string wire form.
func imageParts(blocks []ContentBlock) []oaContentPart {
	var parts []oaContentPart
	for _, b := range blocks {
		if p, ok := oaImagePart(b); ok {
			parts = append(parts, p)
		}
	}
	return parts
}

// oaContentEmpty reports whether a message carries no content at all: nothing,
// or the empty string in its text-only form. Content is `any` now, so the old
// `== ""` test no longer type-checks; a non-string value (the multimodal array)
// always counts as content.
func oaContentEmpty(c any) bool {
	if c == nil {
		return true
	}
	s, ok := c.(string)
	return ok && s == ""
}

// oaText preserves the pre-multimodal wire behavior for text content: an empty
// string used to be dropped by omitempty, but omitempty only drops a nil
// interface, so the empty case is mapped back to nil here. Byte-identical
// bodies for every text-only request.
func oaText(s string) any {
	if s == "" {
		return nil
	}
	return s
}

type oaToolCall struct {
	ID       string `json:"id"`
	Type     string `json:"type"`
	Index    int    `json:"index,omitempty"`
	Function struct {
		Name      string `json:"name"`
		Arguments string `json:"arguments"`
	} `json:"function"`
}

type oaTool struct {
	Type     string `json:"type"`
	Function struct {
		Name        string         `json:"name"`
		Description string         `json:"description"`
		Parameters  map[string]any `json:"parameters"`
	} `json:"function"`
}

type oaThinking struct {
	Type string `json:"type"`
}

type oaReq struct {
	Model    string      `json:"model"`
	Messages []oaMessage `json:"messages"`
	Tools    []oaTool    `json:"tools,omitempty"`
	// MaxTokens and MaxCompletionTokens are mutually exclusive: buildBody fills
	// exactly one of them per Config.MaxTokensField, and omitempty drops the
	// other. Sending both would make OpenAI reject the request.
	MaxTokens           int           `json:"max_tokens,omitempty"`
	MaxCompletionTokens int           `json:"max_completion_tokens,omitempty"`
	Temperature         *float64      `json:"temperature,omitempty"`
	Stop                []string      `json:"stop,omitempty"`
	Thinking            *oaThinking   `json:"thinking,omitempty"`
	ReasoningEffort     string        `json:"reasoning_effort,omitempty"`
	PromptCacheKey      string        `json:"prompt_cache_key,omitempty"`
	Stream              bool          `json:"stream"`
	StreamOptions       *oaStreamOpts `json:"stream_options,omitempty"`
}

type oaStreamOpts struct {
	IncludeUsage bool `json:"include_usage"`
}

// toOpenAIMessages flattens the unified model into OpenAI's role-based format:
// assistant tool_use → tool_calls; user-embedded tool_result → standalone
// role:tool messages; system prompt → leading system message (FR-03.6).
func toOpenAIMessages(system string, msgs []Message) []oaMessage {
	out := make([]oaMessage, 0, len(msgs)+1)
	if system != "" {
		out = append(out, oaMessage{Role: "system", Content: system})
	}
	for _, m := range msgs {
		switch m.Role {
		case RoleAssistant:
			om := oaMessage{Role: "assistant"}
			var text strings.Builder
			var reasoning strings.Builder
			for _, b := range m.Content {
				switch b.Type {
				case BlockText:
					text.WriteString(b.Text)
				case BlockThinking:
					// DeepSeek-style thinking mode requires the previous turn's
					// reasoning_content to be passed back verbatim; dropping it
					// makes the API reject the request with a 400. Thinking text
					// lives in b.Thinking (not b.Text) — see ContentBlock.
					reasoning.WriteString(b.Thinking)
				case BlockToolUse:
					tc := oaToolCall{ID: b.ID, Type: "function"}
					tc.Function.Name = b.Name
					tc.Function.Arguments = string(b.Input)
					if tc.Function.Arguments == "" {
						tc.Function.Arguments = "{}"
					}
					om.ToolCalls = append(om.ToolCalls, tc)
				}
			}
			om.Content = oaText(text.String())
			if s := reasoning.String(); s != "" {
				om.ReasoningContent = s
			}
			// OpenAI requires every assistant message to carry content or
			// tool_calls; Content's omitempty would otherwise serialize a
			// content-less turn to a bare {"role":"assistant"} and the API 400s
			// with "content or tool_calls must be set". Rather than drop such a
			// turn, keep it with a minimal placeholder: a thinking-only turn must
			// stay so its reasoning_content is passed back (DeepSeek-style
			// thinking mode requires it), and keeping the assistant turn also
			// preserves user/assistant alternation for gateways that enforce it
			// (dropping it would leave two adjacent user messages).
			//
			// Image blocks on an assistant turn are ignored: only a user turn may
			// carry image content on this API, and an assistant turn that held
			// nothing but an image (a model echoing a picture back) lands here as
			// empty and takes the placeholder.
			if oaContentEmpty(om.Content) && len(om.ToolCalls) == 0 {
				om.Content = "…"
			}
			out = append(out, om)
		case RoleUser:
			var text strings.Builder
			var parts []oaContentPart
			var toolMsgs []oaMessage
			var toolImgMsgs []oaMessage
			for _, b := range m.Content {
				switch b.Type {
				case BlockText:
					text.WriteString(b.Text)
				case BlockImage:
					if p, ok := oaImagePart(b); ok {
						parts = append(parts, p)
					}
				case BlockToolResult:
					// A Chat Completions tool message takes a string only, so an
					// image inside a tool_result cannot travel there. Send the
					// text part as the tool message and collect any images into
					// toolImgMsgs so ALL contiguous role:"tool" responses are
					// emitted before the synthetic role:"user" image messages —
					// OpenAI-compatible APIs reject a user message wedged between
					// parallel tool results with HTTP 400 (NC-03).
					toolMsgs = append(toolMsgs, oaMessage{Role: "tool", ToolCallID: b.ToolUseID, Content: flattenText(b.Content)})
					if imgs := imageParts(b.Content); len(imgs) > 0 {
						toolImgMsgs = append(toolImgMsgs, oaMessage{Role: "user", Content: imgs, ImageForToolCall: b.ToolUseID})
					}
				}
			}
			out = append(out, toolMsgs...)
			out = append(out, toolImgMsgs...)
			if s := text.String(); s != "" {
				if len(parts) == 0 {
					// F405: Fold pure-text mid-loop harness-injected user messages
					// (TodoReminder, SkillInvocation, task notifications, Settlement
					// prompts) onto the immediately preceding role:"tool" message
					// instead of emitting a standalone role:"user" message.
					// DeepSeek thinking models (drop_thinking=True) strip <think>
					// blocks from every assistant turn before the latest role:"user",
					// invalidating the KV prefix cache back to Turn 1. Real human
					// turns and messages carrying images are never folded.
					if len(toolMsgs) == 0 && len(toolImgMsgs) == 0 && IsHarnessInjected(m) && len(out) > 0 && out[len(out)-1].Role == "tool" {
						prev, _ := out[len(out)-1].Content.(string)
						if prev != "" {
							out[len(out)-1].Content = prev + "\n\n" + s
						} else {
							out[len(out)-1].Content = s
						}
					} else {
						// No image → stay on the string form. Several compatible
						// gateways reject the array shape outright, so it is used
						// only when there is actually an image to carry.
						out = append(out, oaMessage{Role: "user", Content: s})
					}
				} else {
					parts = append([]oaContentPart{{Type: "text", Text: s}}, parts...)
				}
			}
			if len(parts) > 0 {
				out = append(out, oaMessage{Role: "user", Content: parts})
			}
		}
	}
	return out
}

// reasoningElidedPlaceholder stands in for a thinking turn's reasoning_content
// when it was lost upstream (context compaction) yet the turn still replays
// tool_calls. Sending a minimal non-empty value keeps the request valid for
// providers that only require the field to be present; the real content is
// preserved by the compaction layer, so this path is a last resort.
const reasoningElidedPlaceholder = "(reasoning elided by context compaction)"

// sanitizeOpenAIMessages enforces, at the provider boundary, the two structural
// invariants OpenAI-compatible endpoints validate — regardless of what produced
// req.Messages (noa compaction, the built-in compactor, or a host that assembled
// them directly):
//
//   - Every assistant tool_call is answered by a following role:tool message,
//     and every role:tool answers a tool_call still present. A half-pair in
//     either direction is a 400 ("tool_calls must be followed by tool messages"
//     / an unexpected tool message).
//   - In thinking mode, an assistant message replaying tool_calls carries
//     reasoning_content. If a gap slips through despite the upstream repair, a
//     minimal placeholder is sent rather than letting a strict provider reject
//     the bare tool_calls turn.
//
// It is a defensive backstop, not the primary repair: the fixes that keep the
// real content whole upstream should mean the placeholder path never runs. The
// input slice is mutated in place and also returned.
func sanitizeOpenAIMessages(msgs []oaMessage, thinking bool) []oaMessage {
	// Which tool_call ids actually have a role:tool response.
	responded := map[string]bool{}
	for _, m := range msgs {
		if m.Role == "tool" && m.ToolCallID != "" {
			responded[m.ToolCallID] = true
		}
	}
	// Pass 1: drop unanswered tool_calls from each assistant message.
	for i := range msgs {
		if msgs[i].Role != "assistant" || len(msgs[i].ToolCalls) == 0 {
			continue
		}
		kept := make([]oaToolCall, 0, len(msgs[i].ToolCalls))
		for _, tc := range msgs[i].ToolCalls {
			if responded[tc.ID] {
				kept = append(kept, tc)
			}
		}
		msgs[i].ToolCalls = kept
		if thinking && len(kept) > 0 && msgs[i].ReasoningContent == "" {
			msgs[i].ReasoningContent = reasoningElidedPlaceholder
		}
		// An assistant message must carry content or tool_calls; a turn emptied by
		// the drop above would serialize to a bare {"role":"assistant"} and 400.
		if oaContentEmpty(msgs[i].Content) && len(msgs[i].ToolCalls) == 0 {
			msgs[i].Content = "…"
		}
	}
	// Pass 2: drop role:tool messages whose call no longer survives.
	surviving := map[string]bool{}
	for _, m := range msgs {
		if m.Role == "assistant" {
			for _, tc := range m.ToolCalls {
				surviving[tc.ID] = true
			}
		}
	}
	out := make([]oaMessage, 0, len(msgs))
	for _, m := range msgs {
		if m.Role == "tool" && m.ToolCallID != "" && !surviving[m.ToolCallID] {
			continue
		}
		// The synthetic image message attached to a tool result goes whenever
		// that tool result goes: its only reason to exist is to deliver that
		// result's images, so an orphaned one would be a stray image turn with
		// no visible cause.
		if m.ImageForToolCall != "" && !surviving[m.ImageForToolCall] {
			continue
		}
		out = append(out, m)
	}
	return out
}

func flattenText(blocks []ContentBlock) string {
	var s strings.Builder
	for _, b := range blocks {
		if b.Type == BlockText {
			s.WriteString(b.Text)
		}
	}
	return s.String()
}

func (p *openaiProvider) buildBody(req CompletionRequest, stream bool) ([]byte, error) {
	b, _, err := p.buildBodyCtx(context.Background(), req, stream)
	return b, err
}

// buildBodyCtx is buildBody with the run's context, where F370's turn images live
// (turnimages.go) and F409's prompt_cache_key lives (prompt_cache_key.go). Sharing
// the gate with the other two adapters is what keeps a vision verdict from
// depending on the wire format.
func (p *openaiProvider) buildBodyCtx(ctx context.Context, req CompletionRequest, stream bool) ([]byte, attachOutcome, error) {
	b, _, attach, err := p.buildBodyWithCacheKey(ctx, req, stream, false)
	return b, attach, err
}

func (p *openaiProvider) buildBodyWithCacheKey(ctx context.Context, req CompletionRequest, stream, omitCacheKey bool) ([]byte, bool, attachOutcome, error) {
	// A non-empty per-request override (req.Thinking) wins over Config.ThinkingType.
	thinkingType := p.cfg.ThinkingType
	if req.Thinking != "" {
		thinkingType = req.Thinking
	}
	// F201 (R164 缺口①): OmitThinking suppresses the field outright, so a retry
	// with the override cleared is NOT byte-identical to a profile that pins
	// thinking_type="disabled".
	if req.OmitThinking {
		thinkingType = ""
	}
	// F201 (R164 缺口②): the effort is a separate wire field and the production
	// rejection named it too, so the fallback has to drop it as well.
	reasoningEffort := p.cfg.ReasoningEffort
	if req.OmitReasoningEffort {
		reasoningEffort = ""
	}
	// The request is in thinking mode when either a thinking type is set (a
	// `thinking` body field goes out) or a reasoning effort is configured — the
	// same providers that then demand reasoning_content be echoed back.
	thinking := thinkingType != "" || reasoningEffort != ""

	// BudgetImages bounds the per-request image payload before conversion (see
	// imagebudget.go): at this boundary it covers every caller of this adapter.
	//
	// F370: turn pixels are attached first, and only when the capability gate allows
	// it — an unsupported model gets a text notice instead of an image_url part, so
	// the request is one this model can actually answer.
	turnMsgs, attach := applyTurnImages(ctx, p.cfg, req.Messages)
	msgs := toOpenAIMessages(joinSystem(req.System), BudgetImages(turnMsgs))
	msgs = sanitizeOpenAIMessages(msgs, thinking)
	cacheKey := resolvePromptCacheKey(ctx, p.cfg, omitCacheKey)

	body := oaReq{
		Model:          p.cfg.Model,
		Messages:       msgs,
		Temperature:    req.Temperature,
		Stop:           req.Stop,
		PromptCacheKey: cacheKey,
		Stream:         stream,
	}
	// The output cap goes into exactly one key. Reasoning models accept only
	// "max_completion_tokens"; everything else still takes "max_tokens", which
	// stays the default so existing configs are untouched.
	if p.cfg.MaxTokensField == MaxTokensFieldCompletion {
		body.MaxCompletionTokens = req.MaxTokens
	} else {
		body.MaxTokens = req.MaxTokens
	}
	// stream_options.include_usage is a streaming-only field; some gateways reject
	// it on a non-streaming request, so send it only when streaming.
	if stream {
		body.StreamOptions = &oaStreamOpts{IncludeUsage: true}
	}
	if thinkingType != "" {
		body.Thinking = &oaThinking{Type: thinkingType}
	}
	body.ReasoningEffort = reasoningEffort // omitempty drops it when unset
	for _, t := range req.Tools {
		var ot oaTool
		ot.Type = "function"
		ot.Function.Name = t.Name
		ot.Function.Description = t.Description
		ot.Function.Parameters = t.InputSchema
		body.Tools = append(body.Tools, ot)
	}
	b, err := json.Marshal(body)
	return b, cacheKey != "", attach, err
}

// emptyResponseRetries is the DEFAULT bound on how many times a completed-but-
// empty response is re-requested before it is surfaced as-is (override per
// Config with EmptyResponseRetries). Kept low and separate from the
// network-level retries() knob: an empty-response retry re-sends the whole
// prompt (expensive on large contexts), and the failure is effectively binary —
// a transient parser/sampling glitch clears on the next attempt, a deterministic
// stall never does — so a third+ attempt mostly burns tokens.
const emptyResponseRetries = 2

// isEmptyResponseRetryable reports whether a completed response that produced no
// content blocks should be retried. Only a normal stop qualifies: a max_tokens
// truncation is the harness's to escalate (retrying would fight that), and any
// stop that actually carried content never reaches this check.
func isEmptyResponseRetryable(stopReason string) bool {
	return stopReason == "end_turn" || stopReason == ""
}

func (p *openaiProvider) Stream(ctx context.Context, req CompletionRequest) iter.Seq2[StreamEvent, error] {
	return func(yield func(StreamEvent, error) bool) {
		body, sentCacheKey, attach, err := p.buildBodyWithCacheKey(ctx, req, true, false)
		if err != nil {
			yield(StreamEvent{}, err)
			return
		}
		// F370: pixels this attempt carried, so a failure is attributed to vision
		// only when pixels were actually involved.
		attached := attach.Attached
		for attempt := 0; ; attempt++ {
			resp, usedBody, err := sendWithPromptCacheKeyFallback(ctx, p.cfg, p.cfg.BaseURL+"/chat/completions", body, sentCacheKey, func() ([]byte, error) {
				b, _, _, berr := p.buildBodyWithCacheKey(ctx, req, true, true)
				return b, berr
			}, func(r *http.Request) {
				r.Header.Set("content-type", "application/json")
				r.Header.Set("authorization", "Bearer "+p.cfg.APIKey)
				r.Header.Set("accept", "text/event-stream")
			}, "openai")
			body = usedBody
			if promptCacheKeyUnsupported(p.cfg) {
				sentCacheKey = false
			}
			if err != nil {
				noteVisionOutcome(p.cfg, err, attached)
				yield(StreamEvent{}, err)
				return
			}

			// Consume one attempt's stream. State is fresh per attempt (a retry
			// re-reads from a new response). emitted tracks whether any content
			// event was yielded — a retry only happens when nothing was, so the
			// consumer never sees duplicated content across attempts.
			scan := newSSEScanner(resp.Body)
			started := map[int]bool{}
			var stopReason string
			var usage Usage
			emitted := false
			consumerStopped := false
			var streamErr error
			for {
				_, data, serr := scan.next()
				if serr == io.EOF {
					break
				}
				if serr != nil {
					streamErr = serr
					break
				}
				data = strings.TrimSpace(data)
				if data == "" {
					continue
				}
				if data == "[DONE]" {
					break
				}
				evs, sr, u, ok := parseOpenAIFrame(data, started)
				if sr != "" {
					stopReason = sr
				}
				if ok {
					usage = u
				}
				for _, ev := range evs {
					emitted = true
					if !yield(ev, nil) {
						consumerStopped = true
						break
					}
				}
				if consumerStopped {
					break
				}
			}
			resp.Body.Close()

			if consumerStopped {
				return
			}
			if streamErr != nil {
				noteVisionOutcome(p.cfg, streamErr, attached)
				yield(StreamEvent{}, streamErr)
				return
			}
			// Empty completion: re-request a few times before surfacing it. Safe
			// to retry because nothing was yielded downstream this attempt.
			if !emitted && isEmptyResponseRetryable(stopReason) && attempt < p.cfg.emptyRetries() {
				if !backoffSleep(ctx, p.cfg.emptyRetryDelay(attempt)) {
					yield(StreamEvent{}, ctx.Err())
					return
				}
				continue
			}
			// A completed turn that carried pixels proves this model accepts them.
			noteVisionOutcome(p.cfg, nil, attached)
			if !yield(StreamEvent{Type: SEMessageDelta, StopReason: stopReason, Usage: usage}, nil) {
				return
			}
			yield(StreamEvent{Type: SEMessageStop}, nil)
			return
		}
	}
}

// Complete performs a real non-streaming completion: it sends stream:false and
// parses the single JSON response body into a full assistant Message. It returns
// the assembled message, the normalized stop reason, and token usage. A 200
// response whose body is an error object (some gateways do this instead of a 4xx)
// is surfaced as an error rather than an empty completion.
func (p *openaiProvider) Complete(ctx context.Context, req CompletionRequest) (Message, string, Usage, error) {
	body, sentCacheKey, attach, err := p.buildBodyWithCacheKey(ctx, req, false, false)
	if err != nil {
		return Message{}, "", Usage{}, err
	}
	attached := attach.Attached
	for attempt := 0; ; attempt++ {
		resp, usedBody, err := sendWithPromptCacheKeyFallback(ctx, p.cfg, p.cfg.BaseURL+"/chat/completions", body, sentCacheKey, func() ([]byte, error) {
			b, _, _, berr := p.buildBodyWithCacheKey(ctx, req, false, true)
			return b, berr
		}, func(r *http.Request) {
			r.Header.Set("content-type", "application/json")
			r.Header.Set("authorization", "Bearer "+p.cfg.APIKey)
			r.Header.Set("accept", "application/json")
		}, "openai")
		body = usedBody
		if promptCacheKeyUnsupported(p.cfg) {
			sentCacheKey = false
		}
		if err != nil {
			noteVisionOutcome(p.cfg, err, attached)
			return Message{}, "", Usage{}, err
		}
		// Non-streaming: raw is the whole answer as one JSON document, so the cap
		// is the generous completion limit, not the error limit (F127).
		raw, rerr := readBoundedBody("openai", resp, maxCompletionBodyBytes)
		resp.Body.Close()
		if rerr != nil {
			noteVisionOutcome(p.cfg, rerr, attached)
			return Message{}, "", Usage{}, rerr
		}
		msg, stop, usage, perr := parseOpenAIResponse(raw)
		if perr != nil {
			// A 200 carrying an error OBJECT is how some gateways report a refusal,
			// so it takes the same vision classification as a 4xx.
			noteVisionOutcome(p.cfg, perr, attached)
			return Message{}, "", Usage{}, perr
		}
		// Empty completion (no content blocks): re-request a few times before
		// returning it, mirroring the streaming path.
		if len(msg.Content) == 0 && isEmptyResponseRetryable(stop) && attempt < p.cfg.emptyRetries() {
			if !backoffSleep(ctx, p.cfg.emptyRetryDelay(attempt)) {
				return Message{}, "", Usage{}, ctx.Err()
			}
			continue
		}
		noteVisionOutcome(p.cfg, nil, attached) // a 200 that carried pixels proves vision
		return msg, stop, usage, nil
	}
}

// parseOpenAIResponse decodes a non-streaming Chat Completions response body into
// the neutral Message model. reasoning_content/reasoning (a reasoning model's
// thinking) is mapped to a thinking block; content to a text block; tool_calls to
// tool_use blocks — the same shape the streaming path accumulates.
func parseOpenAIResponse(raw []byte) (Message, string, Usage, error) {
	var r struct {
		Choices []struct {
			Message struct {
				Content          string       `json:"content"`
				ReasoningContent string       `json:"reasoning_content"`
				Reasoning        string       `json:"reasoning"`
				ReasoningText    string       `json:"reasoning_text"`
				Refusal          string       `json:"refusal"`
				ToolCalls        []oaToolCall `json:"tool_calls"`
			} `json:"message"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens         int `json:"prompt_tokens"`
			CompletionTokens     int `json:"completion_tokens"`
			PromptCacheHitTokens int `json:"prompt_cache_hit_tokens"`
			PromptTokensDetails  struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
		Error *struct {
			Message string `json:"message"`
			Type    string `json:"type"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return Message{}, "", Usage{}, fmt.Errorf("openai: decode response: %w (body: %s)", err, truncate(string(raw), 500))
	}
	if r.Error != nil {
		return Message{}, "", Usage{}, fmt.Errorf("openai: %s", r.Error.Message)
	}
	var usage Usage
	if r.Usage != nil {
		// F405: Fall back to DeepSeek's top-level prompt_cache_hit_tokens when
		// prompt_tokens_details.cached_tokens is zero (e.g. DeepSeek-native relays).
		cached := r.Usage.PromptTokensDetails.CachedTokens
		if cached == 0 && r.Usage.PromptCacheHitTokens > 0 {
			cached = r.Usage.PromptCacheHitTokens
		}
		usage = Usage{
			InputTokens:     r.Usage.PromptTokens,
			OutputTokens:    r.Usage.CompletionTokens,
			CacheReadTokens: cached,
		}
	}
	if len(r.Choices) == 0 {
		return Message{}, "", usage, fmt.Errorf("openai: empty response (no choices; body: %s)", truncate(string(raw), 500))
	}
	ch := r.Choices[0]
	var blocks []ContentBlock
	if think := pickReasoning(ch.Message.ReasoningContent, ch.Message.Reasoning, ch.Message.ReasoningText); think != "" {
		blocks = append(blocks, ContentBlock{Type: BlockThinking, Thinking: think})
	}
	if ch.Message.Content != "" {
		blocks = append(blocks, TextBlock(ch.Message.Content))
	} else if ch.Message.Refusal != "" {
		// A refused turn carries content:null and the reason in `refusal`. Reading
		// only content would hand the caller an empty assistant turn — the model
		// did answer, it just declined.
		blocks = append(blocks, TextBlock(ch.Message.Refusal))
	}
	for _, tc := range ch.Message.ToolCalls {
		in := tc.Function.Arguments
		if strings.TrimSpace(in) == "" {
			in = "{}"
		}
		blocks = append(blocks, ContentBlock{Type: BlockToolUse, ID: tc.ID, Name: tc.Function.Name, Input: []byte(in)})
	}
	return Message{Role: RoleAssistant, Content: blocks}, mapOpenAIFinish(ch.FinishReason), usage, nil
}

func truncate(s string, max int) string {
	if len(s) <= max {
		return s
	}
	return s[:max] + "…"
}

// pickReasoning returns the thinking text a Chat Completions payload carries,
// taking the first non-empty field in priority order. Gateways disagree on the
// name: reasoning_content is the DeepSeek style; `reasoning` is what OpenRouter
// and vLLM's reasoning parsers emit; `reasoning_text` shows up on some others.
// Reading only one silently drops a whole turn of thinking — and when the model
// puts everything there (an unclosed </think>), the turn decodes to an empty
// message that looks like the model just said nothing. Trying them in order also
// deduplicates: a gateway that echoes the same text in two fields (e.g. chutes.ai
// sends reasoning_content AND reasoning) contributes it once, not twice.
func pickReasoning(fields ...string) string {
	for _, f := range fields {
		if f != "" {
			return f
		}
	}
	return ""
}

func parseOpenAIFrame(data string, started map[int]bool) (evs []StreamEvent, stopReason string, usage Usage, hasUsage bool) {
	var f struct {
		Choices []struct {
			Delta struct {
				Content          string       `json:"content"`
				ReasoningContent string       `json:"reasoning_content"`
				Reasoning        string       `json:"reasoning"`
				ReasoningText    string       `json:"reasoning_text"`
				Refusal          string       `json:"refusal"`
				ToolCalls        []oaToolCall `json:"tool_calls"`
			} `json:"delta"`
			FinishReason string `json:"finish_reason"`
		} `json:"choices"`
		Usage *struct {
			PromptTokens         int `json:"prompt_tokens"`
			CompletionTokens     int `json:"completion_tokens"`
			PromptCacheHitTokens int `json:"prompt_cache_hit_tokens"`
			PromptTokensDetails  struct {
				CachedTokens int `json:"cached_tokens"`
			} `json:"prompt_tokens_details"`
		} `json:"usage"`
	}
	if err := json.Unmarshal([]byte(data), &f); err != nil {
		return nil, "", Usage{}, false
	}
	if f.Usage != nil {
		// F405: Fall back to DeepSeek's top-level prompt_cache_hit_tokens when
		// prompt_tokens_details.cached_tokens is zero.
		cached := f.Usage.PromptTokensDetails.CachedTokens
		if cached == 0 && f.Usage.PromptCacheHitTokens > 0 {
			cached = f.Usage.PromptCacheHitTokens
		}
		usage = Usage{InputTokens: f.Usage.PromptTokens, OutputTokens: f.Usage.CompletionTokens, CacheReadTokens: cached}
		hasUsage = true
	}
	if len(f.Choices) == 0 {
		return nil, "", usage, hasUsage
	}
	ch := f.Choices[0]
	if think := pickReasoning(ch.Delta.ReasoningContent, ch.Delta.Reasoning, ch.Delta.ReasoningText); think != "" {
		evs = append(evs, StreamEvent{Type: SEThinkingDelta, Text: think})
	}
	if ch.Delta.Content != "" {
		evs = append(evs, StreamEvent{Type: SETextDelta, Text: ch.Delta.Content})
	}
	if ch.Delta.Refusal != "" {
		// See parseOpenAIResponse: a refusal streams in `refusal`, not `content`.
		evs = append(evs, StreamEvent{Type: SETextDelta, Text: ch.Delta.Refusal})
	}
	for _, tc := range ch.Delta.ToolCalls {
		if !started[tc.Index] && (tc.ID != "" || tc.Function.Name != "") {
			started[tc.Index] = true
			evs = append(evs, StreamEvent{Type: SEToolUseStart, ToolID: tc.ID, ToolName: tc.Function.Name})
		}
		if tc.Function.Arguments != "" {
			evs = append(evs, StreamEvent{Type: SEToolInputJSON, Text: tc.Function.Arguments})
		}
	}
	if ch.FinishReason != "" {
		stopReason = mapOpenAIFinish(ch.FinishReason)
	}
	return evs, stopReason, usage, hasUsage
}

func mapOpenAIFinish(r string) string {
	switch r {
	case "tool_calls":
		return "tool_use"
	case "stop":
		return "end_turn"
	case "length":
		return "max_tokens"
	default:
		return r
	}
}
