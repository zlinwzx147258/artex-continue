package llm

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"iter"
	"log"
	"net/http"
)

type anthropicProvider struct{ cfg Config }

type anthropicSystemBlock struct {
	Type         string         `json:"type"`
	Text         string         `json:"text"`
	CacheControl map[string]any `json:"cache_control,omitempty"`
}

// anthropicImageSource is Anthropic's nested base64 source object. An image
// block cannot be serialized from the neutral ContentBlock directly: the wire
// shape is {"type":"image","source":{"type":"base64","media_type":…,"data":…}},
// so the boundary converts instead.
type anthropicImageSource struct {
	Type      string `json:"type"` // always "base64"
	MediaType string `json:"media_type"`
	Data      string `json:"data"`
}

// anthropicContentBlock mirrors the neutral ContentBlock except that Image
// carries a nested Source. Keeping a separate type (rather than teaching
// ContentBlock custom JSON) keeps the neutral model free of wire details while
// letting text/thinking/tool_use/tool_result map across unchanged.
type anthropicContentBlock struct {
	Type string `json:"type"`

	// text
	Text string `json:"text,omitempty"`

	// thinking
	Thinking  string `json:"thinking,omitempty"`
	Signature string `json:"signature,omitempty"`

	// tool_use
	ID    string          `json:"id,omitempty"`
	Name  string          `json:"name,omitempty"`
	Input json.RawMessage `json:"input,omitempty"`

	// tool_result — Content is itself a block list and may embed images.
	ToolUseID string                  `json:"tool_use_id,omitempty"`
	Content   []anthropicContentBlock `json:"content,omitempty"`
	IsError   bool                    `json:"is_error,omitempty"`

	// image
	Source *anthropicImageSource `json:"source,omitempty"`

	// prompt-cache breakpoint (F405)
	CacheControl map[string]any `json:"cache_control,omitempty"`
}

type anthropicMessage struct {
	Role    string                  `json:"role"`
	Content []anthropicContentBlock `json:"content"`
}

// toAnthropicContent converts one neutral block list to the Anthropic wire
// shape. Recursive because a tool_result's Content is a block list too, and a
// tool that returns an image must have that image delivered as structured
// content rather than flattened to text.
//
// Blocks with no valid media type are dropped rather than serialized: sending
// an image block with an empty source makes Anthropic reject the whole request,
// which would turn one malformed tool result into a hard failure for the turn.
func toAnthropicContent(blocks []ContentBlock) []anthropicContentBlock {
	out := make([]anthropicContentBlock, 0, len(blocks))
	for _, b := range blocks {
		switch b.Type {
		case BlockText:
			out = append(out, anthropicContentBlock{Type: "text", Text: b.Text})
		case BlockThinking:
			out = append(out, anthropicContentBlock{Type: "thinking", Thinking: b.Thinking, Signature: b.Signature})
		case BlockToolUse:
			in := b.Input
			if len(in) == 0 {
				in = json.RawMessage("{}")
			}
			out = append(out, anthropicContentBlock{Type: "tool_use", ID: b.ID, Name: b.Name, Input: in})
		case BlockToolResult:
			out = append(out, anthropicContentBlock{
				Type:      "tool_result",
				ToolUseID: b.ToolUseID,
				Content:   toAnthropicContent(b.Content),
				IsError:   b.IsError,
			})
		case BlockImage:
			if b.Data == "" || !IsValidImageMediaType(b.MediaType) {
				continue
			}
			out = append(out, anthropicContentBlock{
				Type:   "image",
				Source: &anthropicImageSource{Type: "base64", MediaType: string(b.MediaType), Data: b.Data},
			})
		}
	}
	return out
}

func toAnthropicMessages(msgs []Message) []anthropicMessage {
	out := make([]anthropicMessage, 0, len(msgs))
	for _, m := range msgs {
		out = append(out, anthropicMessage{Role: string(m.Role), Content: toAnthropicContent(m.Content)})
	}
	return out
}

type anthropicReq struct {
	Model         string                 `json:"model"`
	System        []anthropicSystemBlock `json:"system,omitempty"`
	Messages      []anthropicMessage     `json:"messages"`
	Tools         []anthropicTool        `json:"tools,omitempty"`
	MaxTokens     int                    `json:"max_tokens"`
	Temperature   *float64               `json:"temperature,omitempty"`
	StopSequences []string               `json:"stop_sequences,omitempty"`
	Thinking      *anthropicThinking     `json:"thinking,omitempty"`
	OutputConfig  *anthropicOutputConfig `json:"output_config,omitempty"`
	Stream        bool                   `json:"stream"`
}

// anthropicThinking is the "thinking":{"type":"enabled"|"disabled"} switch.
type anthropicThinking struct {
	Type string `json:"type"`
}

// anthropicOutputConfig carries the reasoning strength via
// "output_config":{"effort":"low"|"medium"|"high"|"max"}.
type anthropicOutputConfig struct {
	Effort string `json:"effort"`
}

type anthropicTool struct {
	Name         string         `json:"name"`
	Description  string         `json:"description"`
	InputSchema  map[string]any `json:"input_schema"`
	CacheControl map[string]any `json:"cache_control,omitempty"`
}

func (p *anthropicProvider) buildBody(req CompletionRequest, stream bool) ([]byte, error) {
	b, _, err := p.buildBodyCtx(context.Background(), req, stream)
	return b, err
}

// buildBodyCtx is buildBody with the run's context, which is where F370's turn
// images live (see turnimages.go). Every wire build goes through here, so the
// vision capability gate (P0-2) applies to the Anthropic wire exactly as it does to
// the two OpenAI ones — a gate that only one adapter honoured would leave the
// production anthropic profile (p4, the only other vision-capable one) sending
// pixels to a model that refuses them.
func (p *anthropicProvider) buildBodyCtx(ctx context.Context, req CompletionRequest, stream bool) ([]byte, attachOutcome, error) {
	maxTok := req.MaxTokens
	if maxTok == 0 {
		maxTok = 8192
	}
	// Effective thinking mode: a non-empty per-request override (req.Thinking)
	// wins over Config.ThinkingType. Thinking-type content blocks may be replayed
	// only when thinking is actively "enabled"; any other mode (incl. "disabled")
	// strips them so Anthropic does not reject the request.
	thinkingType := p.cfg.ThinkingType
	thinkingEnabled := thinkingType != ""
	if req.Thinking != "" {
		thinkingType = req.Thinking
		thinkingEnabled = req.Thinking == "enabled"
	}
	// F201 (R164 缺口①): OmitThinking drops the field entirely, so a fallback
	// request is different from a profile that pins thinking_type="disabled"
	// (clearing the override alone fell back to the profile value — R164 measured
	// two byte-identical bodies and a second 400).
	if req.OmitThinking {
		thinkingType = ""
		thinkingEnabled = false
	}
	// F201 (R164 缺口②): the effort is a second, independent assertion of the
	// same mode; the production rejection named it explicitly.
	effort := p.cfg.ReasoningEffort
	if req.OmitReasoningEffort || req.OmitThinking {
		effort = ""
	}
	// F370: pixels travel with the message (TurnImages), gated by the vision
	// capability registry. msgs is request-local; the caller's history is untouched.
	msgs, attach := applyTurnImages(ctx, p.cfg, req.Messages)
	body := anthropicReq{
		Model: p.cfg.Model,
		// BudgetImages runs at the wire boundary right after applyTurnImages
		// (and before thinking-block filtering, role merging, and Anthropic
		// serialization; thinking blocks never carry images so filtering does not
		// change the image count). Placing it here (rather than in the harness)
		// is what makes it a real gate for every caller — harness, compaction
		// summaries, side questions and MCP all funnel through an adapter's
		// buildBody.
		//
		// F370: applyTurnImages runs FIRST (before BudgetImages) and only for the
		// request the gate decided to send pixels on. An unsupported model gets a
		// text notice instead, so its request carries no image at all — that is what
		// turns R361's "换 profile 即 400" into a clear sentence.
		Messages:      toAnthropicMessages(mergeAdjacentSameRole(filterThinkingBlocks(BudgetImages(msgs), thinkingEnabled))),
		MaxTokens:     maxTok,
		Temperature:   req.Temperature,
		StopSequences: req.Stop,
		Stream:        stream,
		System:        buildAnthropicSystem(req),
	}
	for _, t := range req.Tools {
		body.Tools = append(body.Tools, anthropicTool{Name: t.Name, Description: t.Description, InputSchema: t.InputSchema})
	}
	applyAnthropicCacheBreakpoints(&body)
	if thinkingType != "" {
		body.Thinking = &anthropicThinking{Type: thinkingType}
	}
	if effort != "" {
		body.OutputConfig = &anthropicOutputConfig{Effort: effort}
	}
	b, err := json.Marshal(body)
	return b, attach, err
}

// buildAnthropicSystem splits the system prompt at DynamicBoundary, placing a
// cache breakpoint on the static prefix (FR-02.2).
func buildAnthropicSystem(req CompletionRequest) []anthropicSystemBlock {
	if len(req.System) == 0 {
		return nil
	}
	b := req.DynamicBoundary
	if b <= 0 {
		// No boundary set → no cache breakpoint.
		return []anthropicSystemBlock{{Type: "text", Text: joinSystem(req.System)}}
	}
	if b >= len(req.System) {
		// Boundary at/after the end → the whole system prompt is static; cache it
		// all in one block (an all-static prompt should still be cacheable).
		return []anthropicSystemBlock{{Type: "text", Text: joinSystem(req.System), CacheControl: map[string]any{"type": "ephemeral"}}}
	}
	return []anthropicSystemBlock{
		{Type: "text", Text: joinSystem(req.System[:b]), CacheControl: map[string]any{"type": "ephemeral"}},
		{Type: "text", Text: joinSystem(req.System[b:])},
	}
}

// applyAnthropicCacheBreakpoints adds ephemeral prompt-cache breakpoints on the
// last tool definition (when tools are present) and on the last eligible content
// block of the trailing message, keeping total cache_control blocks (including
// system) within Anthropic's 4-breakpoint limit (F405).
func applyAnthropicCacheBreakpoints(body *anthropicReq) {
	const maxBreakpoints = 4
	used := 0
	for _, sb := range body.System {
		if sb.CacheControl != nil {
			used++
		}
	}
	ephemeral := func() map[string]any { return map[string]any{"type": "ephemeral"} }
	if used < maxBreakpoints && len(body.Tools) > 0 {
		body.Tools[len(body.Tools)-1].CacheControl = ephemeral()
		used++
	}
	if used < maxBreakpoints && len(body.Messages) > 0 {
		// Walk backwards from the last message to mark the final cacheable block.
		// Anthropic rejects cache_control on thinking blocks and empty text blocks.
		for mi := len(body.Messages) - 1; mi >= 0; mi-- {
			content := body.Messages[mi].Content
			for bi := len(content) - 1; bi >= 0; bi-- {
				b := content[bi]
				if b.Type == "thinking" {
					continue
				}
				if b.Type == "text" && b.Text == "" {
					continue
				}
				content[bi].CacheControl = ephemeral()
				return
			}
		}
	}
}

func (p *anthropicProvider) Stream(ctx context.Context, req CompletionRequest) iter.Seq2[StreamEvent, error] {
	return func(yield func(StreamEvent, error) bool) {
		body, attach, err := p.buildBodyCtx(ctx, req, true)
		if err != nil {
			yield(StreamEvent{}, err)
			return
		}
		// F370: how many pixels this attempt actually carried, so a failure can be
		// attributed to vision only when pixels were involved.
		attached := attach.Attached
		resp, err := doStream(ctx, p.cfg, p.cfg.BaseURL+"/v1/messages", body, func(r *http.Request) {
			r.Header.Set("content-type", "application/json")
			r.Header.Set("x-api-key", p.cfg.APIKey)
			r.Header.Set("anthropic-version", p.cfg.APIVersion)
			r.Header.Set("accept", "text/event-stream")
		}, "anthropic")
		if err != nil {
			if noteVisionOutcome(p.cfg, err, attached) {
				log.Printf("[llm] vision unsupported for %s/%s — images will be withheld from the next turn",
					redactVisionEndpoint(p.cfg.BaseURL), p.cfg.Model)
			}
			yield(StreamEvent{}, err)
			return
		}
		defer resp.Body.Close()
		scan := newSSEScanner(resp.Body)
		for {
			_, data, serr := scan.next()
			if serr == io.EOF {
				// A stream that ran to completion proves pixels were accepted when
				// this request carried any (F370/NC-05).
				noteVisionOutcome(p.cfg, nil, attached)
				return
			}
			if serr != nil {
				noteVisionOutcome(p.cfg, serr, attached)
				yield(StreamEvent{}, serr)
				return
			}
			if data == "" {
				continue
			}
			ev, ok, perr := parseAnthropicFrame(data)
			if perr != nil {
				noteVisionOutcome(p.cfg, perr, attached)
				yield(StreamEvent{}, perr)
				return
			}
			if !ok {
				continue
			}
			if !yield(ev, nil) {
				return
			}
		}
	}
}

// Complete performs a real non-streaming completion: it sends stream:false and
// parses the single JSON response from /v1/messages into a full assistant
// Message, returning it with the stop reason and normalized usage.
func (p *anthropicProvider) Complete(ctx context.Context, req CompletionRequest) (Message, string, Usage, error) {
	body, attach, err := p.buildBodyCtx(ctx, req, false)
	if err != nil {
		return Message{}, "", Usage{}, err
	}
	attached := attach.Attached
	resp, err := doStream(ctx, p.cfg, p.cfg.BaseURL+"/v1/messages", body, func(r *http.Request) {
		r.Header.Set("content-type", "application/json")
		r.Header.Set("x-api-key", p.cfg.APIKey)
		r.Header.Set("anthropic-version", p.cfg.APIVersion)
		r.Header.Set("accept", "application/json")
	}, "anthropic")
	if err != nil {
		noteVisionOutcome(p.cfg, err, attached)
		return Message{}, "", Usage{}, err
	}
	defer resp.Body.Close()
	// Non-streaming: raw is the whole answer as one JSON document, so the cap is
	// the generous completion limit, not the error limit (F127).
	raw, err := readBoundedBody("anthropic", resp, maxCompletionBodyBytes)
	if err != nil {
		noteVisionOutcome(p.cfg, err, attached)
		return Message{}, "", Usage{}, err
	}
	msg, stop, usage, perr := parseAnthropicResponse(raw)
	if perr != nil {
		noteVisionOutcome(p.cfg, perr, attached)
		return Message{}, "", Usage{}, perr
	}
	noteVisionOutcome(p.cfg, nil, attached) // a 200 that carried pixels proves vision
	return msg, stop, usage, nil
}

// parseAnthropicResponse decodes a non-streaming Messages API response into the
// neutral Message model. Anthropic already speaks the content-block shape, so
// text/thinking/tool_use blocks map across directly.
func parseAnthropicResponse(raw []byte) (Message, string, Usage, error) {
	var r struct {
		Type    string `json:"type"`
		Content []struct {
			Type      string          `json:"type"`
			Text      string          `json:"text"`
			Thinking  string          `json:"thinking"`
			Signature string          `json:"signature"`
			ID        string          `json:"id"`
			Name      string          `json:"name"`
			Input     json.RawMessage `json:"input"`
		} `json:"content"`
		StopReason string          `json:"stop_reason"`
		Usage      *anthropicUsage `json:"usage"`
		Error      *struct {
			Type    string `json:"type"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return Message{}, "", Usage{}, fmt.Errorf("anthropic: decode response: %w (body: %s)", err, truncate(string(raw), 500))
	}
	if r.Error != nil || r.Type == "error" {
		msg := "error response"
		if r.Error != nil {
			msg = r.Error.Message
		}
		return Message{}, "", Usage{}, fmt.Errorf("anthropic: %s", msg)
	}
	var usage Usage
	if r.Usage != nil {
		usage = r.Usage.norm()
	}
	var blocks []ContentBlock
	for _, b := range r.Content {
		switch b.Type {
		case "text":
			if b.Text != "" {
				blocks = append(blocks, TextBlock(b.Text))
			}
		case "thinking":
			blocks = append(blocks, ContentBlock{Type: BlockThinking, Thinking: b.Thinking, Signature: b.Signature})
		case "tool_use":
			in := b.Input
			if len(in) == 0 {
				in = json.RawMessage("{}")
			}
			blocks = append(blocks, ContentBlock{Type: BlockToolUse, ID: b.ID, Name: b.Name, Input: in})
		}
	}
	// F232/R246: StopReason is passed through VERBATIM — this adapter does not
	// normalise it. It needs no normalisation: Anthropic's own vocabulary is
	// already the canonical spelling the rest of the module compares against
	// ("max_tokens" for a cap hit, "end_turn" for a normal finish), which is why
	// the agent package's stopReasonTruncated (agent/compaction.go) matches it
	// directly. Note the package: there is no llm/compaction package — the
	// compactor lives in the fork's agent package. Only adapters whose
	// upstream uses a DIFFERENT word need a mapping (openai.go maps "length" →
	// "max_tokens"). Do not describe this line as normalising.
	return Message{Role: RoleAssistant, Content: blocks}, r.StopReason, usage, nil
}

func parseAnthropicFrame(data string) (StreamEvent, bool, error) {
	var f struct {
		Type         string `json:"type"`
		ContentBlock struct {
			Type string `json:"type"`
			ID   string `json:"id"`
			Name string `json:"name"`
		} `json:"content_block"`
		Delta struct {
			Type        string `json:"type"`
			Text        string `json:"text"`
			PartialJSON string `json:"partial_json"`
			Thinking    string `json:"thinking"`
			Signature   string `json:"signature"`
			StopReason  string `json:"stop_reason"`
		} `json:"delta"`
		Usage   *anthropicUsage `json:"usage"`
		Message struct {
			Usage *anthropicUsage `json:"usage"`
		} `json:"message"`
		Error *struct {
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal([]byte(data), &f); err != nil {
		return StreamEvent{}, false, nil // tolerate non-JSON keepalives
	}
	switch f.Type {
	case "message_start":
		if f.Message.Usage != nil {
			// Anthropic reports the full input side (input + cache read/creation) in
			// BOTH message_start and message_delta. To avoid double-counting when the
			// accumulator folds both events, message_start carries ONLY the input side
			// and message_delta carries ONLY output. The initial output_tokens here is
			// a placeholder (≈1), so drop it — the real output comes from message_delta.
			u := f.Message.Usage.norm()
			u.OutputTokens = 0
			return StreamEvent{Type: SEMessageStart, Usage: u}, true, nil
		}
	case "content_block_start":
		if f.ContentBlock.Type == "tool_use" {
			return StreamEvent{Type: SEToolUseStart, ToolID: f.ContentBlock.ID, ToolName: f.ContentBlock.Name}, true, nil
		}
	case "content_block_delta":
		switch f.Delta.Type {
		case "text_delta":
			return StreamEvent{Type: SETextDelta, Text: f.Delta.Text}, true, nil
		case "thinking_delta":
			return StreamEvent{Type: SEThinkingDelta, Text: f.Delta.Thinking}, true, nil
		case "signature_delta":
			return StreamEvent{Type: SEThinkingSignature, Text: f.Delta.Signature}, true, nil
		case "input_json_delta":
			return StreamEvent{Type: SEToolInputJSON, Text: f.Delta.PartialJSON}, true, nil
		}
	case "message_delta":
		ev := StreamEvent{Type: SEMessageDelta, StopReason: f.Delta.StopReason}
		if f.Usage != nil {
			// Only output here — the input side (input/cache) was already counted at
			// message_start; message_delta re-echoes it, so counting it again would
			// double the input/cache totals.
			ev.Usage = Usage{OutputTokens: f.Usage.OutputTokens}
		}
		return ev, true, nil
	case "message_stop":
		return StreamEvent{Type: SEMessageStop}, true, nil
	case "error":
		msg := "stream error"
		if f.Error != nil {
			msg = f.Error.Message
		}
		return StreamEvent{}, false, fmt.Errorf("anthropic: %s", msg)
	}
	return StreamEvent{}, false, nil
}

type anthropicUsage struct {
	InputTokens              int `json:"input_tokens"`
	OutputTokens             int `json:"output_tokens"`
	CacheReadInputTokens     int `json:"cache_read_input_tokens"`
	CacheCreationInputTokens int `json:"cache_creation_input_tokens"`
}

// norm maps Anthropic usage to the canonical Usage. InputTokens is the TOTAL input
// INCLUDING cached tokens (OpenAI-style: prompt_tokens semantics) — Anthropic's raw
// input_tokens counts only the non-cached portion, so cache read+creation are folded
// in. CacheReadTokens/CacheWriteTokens are the cached SUBSET (⊆ InputTokens).
func (u anthropicUsage) norm() Usage {
	return Usage{
		InputTokens:      u.InputTokens + u.CacheReadInputTokens + u.CacheCreationInputTokens,
		OutputTokens:     u.OutputTokens,
		CacheReadTokens:  u.CacheReadInputTokens,
		CacheWriteTokens: u.CacheCreationInputTokens,
	}
}

// filterThinkingBlocks normalizes message history before it is sent to the
// Anthropic Messages API. It strips thinking-type content blocks when thinking
// is disabled (Anthropic rejects replayed thinking blocks without the thinking
// parameter enabled), and drops any message left with no content blocks —
// Anthropic rejects an empty content array. An empty message arrives here two
// ways: a thinking-only turn that collapses to empty once thinking is stripped,
// or an empty/truncated assistant turn (only reasoning, or nothing) that was
// recorded with no text or tool_use. (A thinking-only turn WITH thinking
// enabled keeps its thinking block — that is valid content and must be
// replayed.)
func filterThinkingBlocks(msgs []Message, thinkingEnabled bool) []Message {
	out := make([]Message, 0, len(msgs))
	for _, m := range msgs {
		content := m.Content
		if !thinkingEnabled {
			filtered := make([]ContentBlock, 0, len(content))
			for _, b := range content {
				if b.Type != BlockThinking {
					filtered = append(filtered, b)
				}
			}
			content = filtered
		}
		if len(content) == 0 {
			continue // empty content array is rejected by Anthropic — drop it
		}
		if len(content) == len(m.Content) {
			out = append(out, m)
		} else {
			out = append(out, Message{Role: m.Role, Content: content})
		}
	}
	return out
}

// mergeAdjacentSameRole coalesces consecutive same-role messages into one by
// concatenating their content blocks. Anthropic requires messages to alternate
// user/assistant; dropping an empty turn in filterThinkingBlocks can leave two
// adjacent user messages (e.g. a tool result followed by a resume nudge, once
// the empty assistant between them is gone), which the API would reject with
// "roles must alternate". Merging preserves alternation without losing content.
// A fresh content slice is built on merge so the caller's message backing
// arrays are never mutated.
func mergeAdjacentSameRole(msgs []Message) []Message {
	out := make([]Message, 0, len(msgs))
	for _, m := range msgs {
		if n := len(out); n > 0 && out[n-1].Role == m.Role {
			merged := make([]ContentBlock, 0, len(out[n-1].Content)+len(m.Content))
			merged = append(merged, out[n-1].Content...)
			merged = append(merged, m.Content...)
			out[n-1].Content = merged
			continue
		}
		out = append(out, m)
	}
	return out
}
