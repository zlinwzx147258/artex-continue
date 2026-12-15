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

// openaiResponsesProvider speaks the OpenAI Responses API (POST /v1/responses),
// a different wire protocol from Chat Completions: the system prompt is a
// top-level `instructions`, history is a flat `input` array of items
// (message / function_call / function_call_output), tools are flattened, the
// output cap is `max_output_tokens`, reasoning strength is `reasoning.effort`,
// and streaming uses many named SSE events (response.output_text.delta, …)
// instead of choices[].delta. It translates all of that to and from the neutral
// content-block model so the harness is unchanged.
//
// It is stateless: store is false and the full history is sent every call, so it
// composes with the host's own transcript/compaction (no previous_response_id).
type openaiResponsesProvider struct{ cfg Config }

// ---- request ----

type orReq struct {
	Model           string        `json:"model"`
	Instructions    string        `json:"instructions,omitempty"`
	Input           []orInputItem `json:"input"`
	Tools           []orTool      `json:"tools,omitempty"`
	MaxOutputTokens int           `json:"max_output_tokens,omitempty"`
	Reasoning       *orReasoning  `json:"reasoning,omitempty"`
	Temperature     *float64      `json:"temperature,omitempty"`
	PromptCacheKey  string        `json:"prompt_cache_key,omitempty"`
	Stream          bool          `json:"stream"`
	Store           bool          `json:"store"`
}

type orReasoning struct {
	Effort string `json:"effort"`
}

// orInputItem is a union: a message (Role+Content, no Type) or a typed
// function_call / function_call_output item. omitempty keeps each shape minimal
// so the API sees exactly one well-formed variant per item.
//
// Content is `any`: a text-only message keeps sending a plain string (the
// shape every deployment accepts) while a message with an image sends the
// array form [{"type":"input_text",…},{"type":"input_image",…}]. Note the
// Responses part types differ from Chat Completions, and input_image's
// image_url is a flat string rather than a nested object.
type orInputItem struct {
	Type      string `json:"type,omitempty"`
	Role      string `json:"role,omitempty"`
	Content   any    `json:"content,omitempty"`
	CallID    string `json:"call_id,omitempty"`
	Name      string `json:"name,omitempty"`
	Arguments string `json:"arguments,omitempty"`
	Output    string `json:"output,omitempty"`
}

// orContentPart is one element of the Responses multimodal `content` array.
type orContentPart struct {
	Type     string `json:"type"`
	Text     string `json:"text,omitempty"`
	ImageURL string `json:"image_url,omitempty"`
}

// orContentEmpty mirrors oaContentEmpty for the Responses input item: a nil or
// empty-string content is empty, anything else (the part array) is not.
func orContentEmpty(c any) bool {
	if c == nil {
		return true
	}
	s, ok := c.(string)
	return ok && s == ""
}

// orImagePart renders a neutral image block as an input_image part, reporting
// false for a block the API would reject (unknown media type, no data) so the
// caller can skip it — a malformed part fails the whole request, not one block.
func orImagePart(b ContentBlock) (orContentPart, bool) {
	if b.Type != BlockImage || b.Data == "" || !IsValidImageMediaType(b.MediaType) {
		return orContentPart{}, false
	}
	return orContentPart{Type: "input_image", ImageURL: "data:" + string(b.MediaType) + ";base64," + b.Data}, true
}

type orTool struct {
	Type        string         `json:"type"` // "function"
	Name        string         `json:"name"`
	Description string         `json:"description,omitempty"`
	Parameters  map[string]any `json:"parameters,omitempty"`
}

func (p *openaiResponsesProvider) buildBody(req CompletionRequest, stream bool) ([]byte, error) {
	b, _, err := p.buildBodyCtx(context.Background(), req, stream)
	return b, err
}

// buildBodyCtx is buildBody with the run's context, where F370's turn images live
// (turnimages.go) and F409's prompt_cache_key lives (prompt_cache_key.go). Same
// gate as the other two adapters, so a vision verdict does not depend on the wire
// format.
func (p *openaiResponsesProvider) buildBodyCtx(ctx context.Context, req CompletionRequest, stream bool) ([]byte, attachOutcome, error) {
	b, _, attach, err := p.buildBodyWithCacheKey(ctx, req, stream, false)
	return b, attach, err
}

func (p *openaiResponsesProvider) buildBodyWithCacheKey(ctx context.Context, req CompletionRequest, stream, omitCacheKey bool) ([]byte, bool, attachOutcome, error) {
	// F370: pixels travel with the message, gated by the vision capability registry.
	// An unsupported model gets a text notice instead, so the request is one it can
	// actually answer.
	turnMsgs, attach := applyTurnImages(ctx, p.cfg, req.Messages)
	cacheKey := resolvePromptCacheKey(ctx, p.cfg, omitCacheKey)
	body := orReq{
		Model:        p.cfg.Model,
		Instructions: joinSystem(req.System),
		// BudgetImages bounds the per-request image payload before conversion (see
		// imagebudget.go): at this boundary it covers every caller of this adapter.
		Input:           toResponsesInput(BudgetImages(turnMsgs)),
		MaxOutputTokens: req.MaxTokens,
		Temperature:     req.Temperature,
		PromptCacheKey:  cacheKey,
		Stream:          stream,
		Store:           false, // stateless: full history sent each call
	}
	// reasoning.effort is the Responses equivalent of reasoning_effort. A
	// per-request "disabled" (compaction's summary call) suppresses it; otherwise
	// send it only when configured. F201 (R164 缺口①②): OmitThinking /
	// OmitReasoningEffort make the fallback request genuinely different from one
	// that merely cleared the override (the profile's own defaults would
	// otherwise reappear verbatim).
	if !req.OmitThinking && req.Thinking != "disabled" && !req.OmitReasoningEffort && p.cfg.ReasoningEffort != "" {
		body.Reasoning = &orReasoning{Effort: p.cfg.ReasoningEffort}
	}
	for _, t := range req.Tools {
		body.Tools = append(body.Tools, orTool{Type: "function", Name: t.Name, Description: t.Description, Parameters: t.InputSchema})
	}
	b, err := json.Marshal(body)
	return b, cacheKey != "", attach, err
}

// toResponsesInput flattens neutral messages into Responses input items: text
// becomes a role message (string content), tool_use becomes a function_call, and
// tool_result becomes a function_call_output. Thinking blocks are dropped on
// replay (mirrors the Chat Completions adapter's default and avoids echoing
// provider-specific reasoning state the Responses API manages itself).
//
// Image blocks are carried as input_image parts in a message's content array.
// function_call_output.output is a string, so it cannot carry one: a
// tool_result's images join the image accumulator, so they travel in the same
// user message as the text that follows. (The Responses API resolves call_id by
// value, not by adjacency, so it is safe there; the Chat Completions adapter has
// to answer each tool_call in order, which is why it places the user message
// after the tool message as well.)
func toResponsesInput(msgs []Message) []orInputItem {
	var out []orInputItem
	for _, m := range msgs {
		// F409 (parity with F405 openai.go): Fold pure-text mid-loop
		// harness-injected RoleUser messages (TodoReminder, SkillInvocation,
		// task notifications, Settlement prompts) onto the immediately
		// preceding function_call_output instead of emitting a standalone
		// role:"user" item. DeepSeek thinking models behind /v1/responses
		// gateways strip prior reasoning across new user turns, invalidating
		// the KV prefix cache back to Turn 1. Real human turns and messages
		// carrying images or tool blocks are never folded.
		if IsHarnessInjected(m) && len(out) > 0 && out[len(out)-1].Type == "function_call_output" {
			if s := m.Text(); s != "" {
				if out[len(out)-1].Output != "" {
					out[len(out)-1].Output += "\n\n" + s
				} else {
					out[len(out)-1].Output = s
				}
			}
			continue
		}
		role := string(m.Role)
		var text strings.Builder
		// parts is the ordered content of the message being accumulated: text
		// runs and image parts, in the order the blocks appear. Keeping them in
		// ONE list is what preserves the source order — a text run that follows
		// an image stays after it.
		var parts []orContentPart
		flushText := func() {
			s := text.String()
			text.Reset()
			if s != "" {
				parts = append(parts, orContentPart{Type: "input_text", Text: s})
			}
		}
		// flush emits everything accumulated so far as one role message.
		//
		// Text-only content keeps the plain string form: several compatible
		// gateways reject the part array outright, so it is used only when an
		// image is actually present.
		flush := func() {
			flushText()
			if len(parts) == 0 {
				return
			}
			if len(parts) == 1 && parts[0].Type == "input_text" {
				out = append(out, orInputItem{Role: role, Content: parts[0].Text})
				parts = nil
				return
			}
			out = append(out, orInputItem{Role: role, Content: parts})
			parts = nil
		}
		for _, b := range m.Content {
			switch b.Type {
			case BlockText:
				text.WriteString(b.Text)
			case BlockImage:
				flushText() // text before this image must stay before it
				if p, ok := orImagePart(b); ok {
					parts = append(parts, p)
				}
			case BlockToolUse:
				flush()
				args := string(b.Input)
				if strings.TrimSpace(args) == "" {
					args = "{}"
				}
				out = append(out, orInputItem{Type: "function_call", CallID: b.ID, Name: b.Name, Arguments: args})
			case BlockToolResult:
				flush()
				out = append(out, orInputItem{Type: "function_call_output", CallID: b.ToolUseID, Output: flattenText(b.Content)})
				// output is a string, so the images it carried cannot travel on
				// it. They are appended to the accumulator instead of being
				// emitted as their own user item: emitted separately they became
				// [image] BEFORE the ["caption"] text that follows the
				// tool_result, reordering the turn. Accumulated, they end up in
				// the same user message as that text, in source order.
				for _, img := range orImageParts(b.Content) {
					parts = append(parts, img)
				}
			}
		}
		flush()
	}
	return out
}

// orImageParts collects the serializable image blocks of a block list, skipping
// malformed ones (same rule as orImagePart). Returns nil when there is none.
func orImageParts(blocks []ContentBlock) []orContentPart {
	var parts []orContentPart
	for _, b := range blocks {
		if p, ok := orImagePart(b); ok {
			parts = append(parts, p)
		}
	}
	return parts
}

func (p *openaiResponsesProvider) setHeaders(r *http.Request) {
	r.Header.Set("content-type", "application/json")
	r.Header.Set("authorization", "Bearer "+p.cfg.APIKey)
}

// ---- streaming ----

func (p *openaiResponsesProvider) Stream(ctx context.Context, req CompletionRequest) iter.Seq2[StreamEvent, error] {
	return func(yield func(StreamEvent, error) bool) {
		body, sentCacheKey, attach, err := p.buildBodyWithCacheKey(ctx, req, true, false)
		if err != nil {
			yield(StreamEvent{}, err)
			return
		}
		// F370: pixels this attempt carried, so a failure is attributed to vision
		// only when pixels were actually involved.
		attached := attach.Attached
		resp, _, err := sendWithPromptCacheKeyFallback(ctx, p.cfg, p.cfg.BaseURL+"/responses", body, sentCacheKey, func() ([]byte, error) {
			b, _, _, berr := p.buildBodyWithCacheKey(ctx, req, true, true)
			return b, berr
		}, func(r *http.Request) {
			p.setHeaders(r)
			r.Header.Set("accept", "text/event-stream")
		}, "openai-responses")
		if err != nil {
			noteVisionOutcome(p.cfg, err, attached)
			yield(StreamEvent{}, err)
			return
		}
		defer resp.Body.Close()
		scan := newSSEScanner(resp.Body)
		for {
			event, data, serr := scan.next()
			if serr == io.EOF {
				// A stream that ran to completion proves pixels were accepted when
				// this request carried any (F370).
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
			ev, ok, perr := parseResponsesFrame(event, data)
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

// parseResponsesFrame maps one named Responses SSE event to a neutral
// StreamEvent. Unrecognized events (response.created, *.in_progress, item.done,
// content_part.*, etc.) return ok=false and are skipped.
func parseResponsesFrame(event, data string) (StreamEvent, bool, error) {
	// The event name is authoritative; some gateways omit the SSE `event:` line
	// and put the discriminator only in the JSON `type` field, so fall back to it.
	var f struct {
		Type string `json:"type"`
		// output_item.added: item carries the function_call id/name.
		Item struct {
			Type      string `json:"type"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"item"`
		Delta    string `json:"delta"` // *_text.delta / function_call_arguments.delta
		Response struct {
			Status            string `json:"status"`
			IncompleteDetails *struct {
				Reason string `json:"reason"`
			} `json:"incomplete_details"`
			Usage *orUsage `json:"usage"`
			// response.failed carries its reason HERE, nested one level below the
			// event: {"type":"response.failed","response":{"status":"failed",
			// "error":{"code":"insufficient_quota","message":"..."}}}. Reading
			// only the top-level error left f.Error nil, so the message degraded
			// to the bare "stream error" — which matched no quota marker, so an
			// exhausted account was classified as retryable and re-burned on a
			// 750ms loop (F197). Code is kept because OpenAI gates the machine
			// class there (insufficient_quota / rate_limit_exceeded / invalid_api_key)
			// and error markers are what the retry classifiers match on.
			Error *orError `json:"error"`
		} `json:"response"`
		// The top-level error event: {"type":"error","code":"...","message":"..."}.
		// Code and Message sit at the top level here, not inside `error`, so both
		// shapes are read and merged below.
		Error   *orError `json:"error"`
		Code    string   `json:"code"`
		Message string   `json:"message"`
	}
	if err := json.Unmarshal([]byte(data), &f); err != nil {
		return StreamEvent{}, false, nil // tolerate keepalives / non-JSON
	}
	kind := event
	if kind == "" {
		kind = f.Type
	}
	switch kind {
	case "response.output_item.added":
		if f.Item.Type == "function_call" {
			return StreamEvent{Type: SEToolUseStart, ToolID: f.Item.CallID, ToolName: f.Item.Name}, true, nil
		}
	case "response.output_text.delta":
		if f.Delta != "" {
			return StreamEvent{Type: SETextDelta, Text: f.Delta}, true, nil
		}
	case "response.reasoning_summary_text.delta", "response.reasoning_text.delta":
		if f.Delta != "" {
			return StreamEvent{Type: SEThinkingDelta, Text: f.Delta}, true, nil
		}
	case "response.function_call_arguments.delta":
		if f.Delta != "" {
			return StreamEvent{Type: SEToolInputJSON, Text: f.Delta}, true, nil
		}
	case "response.completed", "response.incomplete":
		ev := StreamEvent{Type: SEMessageDelta, StopReason: "end_turn"}
		if f.Response.IncompleteDetails != nil && f.Response.IncompleteDetails.Reason == "max_output_tokens" {
			ev.StopReason = "max_tokens"
		}
		if f.Response.Usage != nil {
			ev.Usage = f.Response.Usage.norm()
		}
		return ev, true, nil
	case "response.failed", "error":
		// Prefer the nested response.error on response.failed, then the top-level
		// error event, then the top-level code. Never fall back to a bare
		// "stream error": that string carries no quota/4xx/overload marker, so
		// every classifier downstream (same-provider retry, quota failover,
		// breaker) would treat an unrecoverable cause as transient and replay it
		// — the F197 750ms loop.
		msg := f.Response.Error.text()
		if msg == "" {
			msg = f.Error.text()
		}
		if msg == "" {
			// Top-level `error` event: code and message are siblings, so combine
			// them the same way orError.text() would.
			msg = (&orError{Code: f.Code, Message: f.Message}).text()
		}
		if msg == "" {
			if f.Response.Status != "" {
				msg = "stream error (response status " + f.Response.Status + ")"
			} else {
				msg = "stream error"
			}
		}
		return StreamEvent{}, false, fmt.Errorf("openai-responses: %s", msg)
	}
	return StreamEvent{}, false, nil
}

// ---- non-streaming ----

func (p *openaiResponsesProvider) Complete(ctx context.Context, req CompletionRequest) (Message, string, Usage, error) {
	body, sentCacheKey, attach, err := p.buildBodyWithCacheKey(ctx, req, false, false)
	if err != nil {
		return Message{}, "", Usage{}, err
	}
	attached := attach.Attached
	resp, _, err := sendWithPromptCacheKeyFallback(ctx, p.cfg, p.cfg.BaseURL+"/responses", body, sentCacheKey, func() ([]byte, error) {
		b, _, _, berr := p.buildBodyWithCacheKey(ctx, req, false, true)
		return b, berr
	}, func(r *http.Request) {
		p.setHeaders(r)
		r.Header.Set("accept", "application/json")
	}, "openai-responses")
	if err != nil {
		noteVisionOutcome(p.cfg, err, attached)
		return Message{}, "", Usage{}, err
	}
	defer resp.Body.Close()
	// Non-streaming: raw is the whole answer as one JSON document, so the cap is
	// the generous completion limit, not the error limit (F127).
	raw, err := readBoundedBody("openai-responses", resp, maxCompletionBodyBytes)
	if err != nil {
		noteVisionOutcome(p.cfg, err, attached)
		return Message{}, "", Usage{}, err
	}
	msg, stop, usage, perr := parseResponsesResponse(raw)
	if perr != nil {
		// A 200 carrying an error object is how some gateways report a refusal, so
		// it takes the same vision classification as a 4xx.
		noteVisionOutcome(p.cfg, perr, attached)
		return Message{}, "", Usage{}, perr
	}
	noteVisionOutcome(p.cfg, nil, attached) // a 200 that carried pixels proves vision
	return msg, stop, usage, nil
}

// orError is the OpenAI error object. The same shape appears at the top level of
// an `error` event and nested under `response` on `response.failed`; both carry a
// machine-readable code (insufficient_quota, rate_limit_exceeded, …) that the
// quota/failover classifiers match on, so it must survive into the error text.
type orError struct {
	Code    string `json:"code"`
	Message string `json:"message"`
	Type    string `json:"type"`
}

// text renders the error as "<code>: <message>", degrading to whichever field is
// present. The code goes first so a bare classification marker is still visible
// when a gateway sends only the code and no message.
func (e *orError) text() string {
	if e == nil {
		return ""
	}
	switch {
	case e.Code != "" && e.Message != "":
		return e.Code + ": " + e.Message
	case e.Message != "":
		return e.Message
	case e.Code != "":
		return e.Code
	default:
		return e.Type
	}
}

type orUsage struct {
	InputTokens          int `json:"input_tokens"`
	OutputTokens         int `json:"output_tokens"`
	PromptCacheHitTokens int `json:"prompt_cache_hit_tokens"`
	InputTokensDetails   struct {
		CachedTokens int `json:"cached_tokens"`
	} `json:"input_tokens_details"`
}

// norm maps Responses usage to the canonical Usage. InputTokens already counts
// the full input including cached tokens (OpenAI semantics); CacheReadTokens is
// the cached subset. Falls back to DeepSeek's top-level prompt_cache_hit_tokens
// when input_tokens_details.cached_tokens is zero (F409, parity with openai.go).
func (u orUsage) norm() Usage {
	cached := u.InputTokensDetails.CachedTokens
	if cached == 0 && u.PromptCacheHitTokens > 0 {
		cached = u.PromptCacheHitTokens
	}
	return Usage{
		InputTokens:     u.InputTokens,
		OutputTokens:    u.OutputTokens,
		CacheReadTokens: cached,
	}
}

// parseResponsesResponse decodes a non-streaming /v1/responses body into the
// neutral Message: output message text → text block, reasoning summary →
// thinking block, function_call → tool_use block (ID = call_id).
func parseResponsesResponse(raw []byte) (Message, string, Usage, error) {
	var r struct {
		Output []struct {
			Type    string `json:"type"`
			Role    string `json:"role"`
			Content []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"content"`
			Summary []struct {
				Type string `json:"type"`
				Text string `json:"text"`
			} `json:"summary"`
			CallID    string `json:"call_id"`
			Name      string `json:"name"`
			Arguments string `json:"arguments"`
		} `json:"output"`
		Status            string `json:"status"`
		IncompleteDetails *struct {
			Reason string `json:"reason"`
		} `json:"incomplete_details"`
		Usage *orUsage `json:"usage"`
		// Same shape as the stream event, so the code (insufficient_quota, …)
		// must be kept here too: dropping it left a bare provider message that
		// no quota classifier could match, sending the caller off to retry an
		// unrecoverable failure (F197).
		Error *orError `json:"error"`
	}
	if err := json.Unmarshal(raw, &r); err != nil {
		return Message{}, "", Usage{}, fmt.Errorf("openai-responses: decode response: %w (body: %s)", err, truncate(string(raw), 500))
	}
	if r.Error != nil {
		return Message{}, "", Usage{}, fmt.Errorf("openai-responses: %s", r.Error.text())
	}
	var usage Usage
	if r.Usage != nil {
		usage = r.Usage.norm()
	}
	var blocks []ContentBlock
	hasToolCall := false
	for _, item := range r.Output {
		switch item.Type {
		case "message":
			for _, c := range item.Content {
				if c.Type == "output_text" && c.Text != "" {
					blocks = append(blocks, TextBlock(c.Text))
				}
			}
		case "reasoning":
			// A reasoning item carries its thinking in `summary` (summary_text parts)
			// and/or in `content` (reasoning_text parts). The streaming path already
			// accepts both — response.reasoning_summary_text.delta and
			// response.reasoning_text.delta — so read both here too; taking only
			// `summary` drops the whole turn's thinking on models that fill `content`.
			var think strings.Builder
			for _, s := range item.Summary {
				think.WriteString(s.Text)
			}
			for _, c := range item.Content {
				if c.Type == "reasoning_text" {
					think.WriteString(c.Text)
				}
			}
			if think.Len() > 0 {
				blocks = append(blocks, ContentBlock{Type: BlockThinking, Thinking: think.String()})
			}
		case "function_call":
			args := item.Arguments
			if strings.TrimSpace(args) == "" {
				args = "{}"
			}
			blocks = append(blocks, ContentBlock{Type: BlockToolUse, ID: item.CallID, Name: item.Name, Input: []byte(args)})
			hasToolCall = true
		}
	}
	stop := "end_turn"
	if hasToolCall {
		stop = "tool_use"
	}
	if r.IncompleteDetails != nil && r.IncompleteDetails.Reason == "max_output_tokens" {
		stop = "max_tokens"
	}
	return Message{Role: RoleAssistant, Content: blocks}, stop, usage, nil
}
