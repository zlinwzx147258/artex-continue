package llm

import (
	"encoding/json"
	"strings"
	"testing"
)

// A 1x1 PNG, base64 only (never a data: URI — that is what ContentBlock.Data
// carries; each adapter builds its own URI).
const tinyPNGB64 = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="

// contentShape reports whether a serialized `content` value is the legacy
// string form or the multimodal array form — the distinction the whole
// compatibility rule hangs on.
func contentShape(t *testing.T, c any) string {
	t.Helper()
	raw, err := json.Marshal(c)
	if err != nil {
		t.Fatalf("marshal content: %v", err)
	}
	s := string(raw)
	switch {
	case s == "null":
		return "null"
	case strings.HasPrefix(s, `"`):
		return "string"
	case strings.HasPrefix(s, `[`):
		return "array"
	}
	return "other:" + s
}

// openAIContents marshals a request through the real buildBody and returns each
// message's raw `content` plus its role, so the assertions are made on the wire
// shape rather than on the Go struct.
func openAIContents(t *testing.T, msgs []Message) ([]string, []json.RawMessage) {
	t.Helper()
	p := &openaiProvider{cfg: Config{Model: "gpt-4o"}}
	raw, err := p.buildBody(CompletionRequest{Messages: msgs}, false)
	if err != nil {
		t.Fatalf("buildBody: %v", err)
	}
	var body struct {
		Messages []struct {
			Role    string          `json:"role"`
			Content json.RawMessage `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode body: %v (%s)", err, raw)
	}
	roles := make([]string, 0, len(body.Messages))
	contents := make([]json.RawMessage, 0, len(body.Messages))
	for _, m := range body.Messages {
		roles = append(roles, m.Role)
		contents = append(contents, m.Content)
	}
	return roles, contents
}

// TestOpenAITextOnlyUserStaysStringContent is the backward-compatibility
// contract: without an image, `content` must remain a plain JSON string, because
// several OpenAI-compatible gateways reject the array form outright.
func TestOpenAITextOnlyUserStaysStringContent(t *testing.T) {
	roles, contents := openAIContents(t, []Message{UserText("看图")})
	if len(contents) != 1 || roles[0] != "user" {
		t.Fatalf("messages=%v", roles)
	}
	if got := string(contents[0]); got != `"看图"` {
		t.Fatalf("text-only content = %s, want a JSON string", got)
	}

	// Same at the struct level: the transition value is a string, so nothing in
	// the ad-hoc paths (and no test doing a string assertion) changes shape.
	out := toOpenAIMessages("", []Message{UserText("hi")})
	if s, ok := out[0].Content.(string); !ok || s != "hi" {
		t.Fatalf("struct content = %#v, want string \"hi\"", out[0].Content)
	}
}

// TestOpenAIUserImageSendsArrayContent: a user turn with an image switches to
// the array form, with the text first and an image_url data URI after it.
func TestOpenAIUserImageSendsArrayContent(t *testing.T) {
	msg := Message{Role: RoleUser, Content: []ContentBlock{TextBlock("看图"), ImageBlock(ImagePNG, tinyPNGB64)}}
	roles, contents := openAIContents(t, []Message{msg})
	if len(contents) != 1 || roles[0] != "user" {
		t.Fatalf("messages=%v", roles)
	}
	var parts []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		ImageURL *struct {
			URL string `json:"url"`
		} `json:"image_url"`
	}
	if err := json.Unmarshal(contents[0], &parts); err != nil {
		t.Fatalf("content is not the array form: %v (%s)", err, contents[0])
	}
	if len(parts) != 2 || parts[0].Type != "text" || parts[0].Text != "看图" {
		t.Fatalf("parts=%+v", parts)
	}
	if parts[1].Type != "image_url" || parts[1].ImageURL == nil {
		t.Fatalf("image part malformed: %+v", parts[1])
	}
	want := "data:image/png;base64," + tinyPNGB64
	if parts[1].ImageURL.URL != want {
		t.Fatalf("url=%q, want %q", parts[1].ImageURL.URL, want)
	}
	if !strings.HasPrefix(parts[1].ImageURL.URL, "data:image/png;base64,") {
		t.Fatalf("url is not a base64 data URI: %q", parts[1].ImageURL.URL)
	}
}

// An image-only user turn must still emit a message (the array), not be dropped
// for lacking text.
func TestOpenAIUserImageOnlySendsArrayContent(t *testing.T) {
	out := toOpenAIMessages("", []Message{UserImage(ImageWebP, tinyPNGB64, "")})
	if len(out) != 1 {
		t.Fatalf("want 1 message, got %d: %+v", len(out), out)
	}
	if contentShape(t, out[0].Content) != "array" {
		t.Fatalf("content=%#v, want array", out[0].Content)
	}
	if !strings.Contains(mustJSON(t, out[0].Content), `data:image/webp;base64,`) {
		t.Fatalf("webp data URI missing: %s", mustJSON(t, out[0].Content))
	}
}

func mustJSON(t *testing.T, v any) string {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatalf("marshal: %v", err)
	}
	return string(raw)
}

// TestOpenAIDropsInvalidImageBlocks: a block with an unknown media type or no
// data is skipped rather than serialized — a malformed data URI would make the
// whole request 400. A turn holding nothing else stays on the (valid) string
// form instead of becoming an empty array.
func TestOpenAIDropsInvalidImageBlocks(t *testing.T) {
	bad := []ContentBlock{
		ImageBlock(ImageMediaType("image/tiff"), tinyPNGB64), // unsupported type
		ImageBlock(ImagePNG, ""),                             // no pixels
		{Type: BlockImage},                                   // nothing set
	}
	out := toOpenAIMessages("", []Message{{Role: RoleUser, Content: bad}})
	if len(out) != 0 {
		t.Fatalf("malformed image blocks were serialized: %+v", out)
	}

	// With text alongside, the text survives and stays a string.
	out = toOpenAIMessages("", []Message{{Role: RoleUser, Content: append([]ContentBlock{TextBlock("hi")}, bad...)}})
	if len(out) != 1 || contentShape(t, out[0].Content) != "string" {
		t.Fatalf("want one string-content user message, got %+v", out)
	}

	// A valid block next to an invalid one: only the valid one goes out.
	mixed := []ContentBlock{ImageBlock(ImageMediaType("image/tiff"), tinyPNGB64), ImageBlock(ImageJPEG, tinyPNGB64)}
	out = toOpenAIMessages("", []Message{{Role: RoleUser, Content: mixed}})
	if len(out) != 1 {
		t.Fatalf("want 1 message, got %+v", out)
	}
	s := mustJSON(t, out[0].Content)
	if strings.Contains(s, "image/tiff") || !strings.Contains(s, "data:image/jpeg;base64,") {
		t.Fatalf("invalid block not dropped / valid block lost: %s", s)
	}
}

// TestOpenAIAssistantImageIgnored: only a user turn may carry image content, so
// an assistant image block is dropped rather than rendered. A turn left with
// nothing keeps the placeholder so the request does not 400 on a bare assistant.
func TestOpenAIAssistantImageIgnored(t *testing.T) {
	out := toOpenAIMessages("", []Message{{Role: RoleAssistant, Content: []ContentBlock{
		TextBlock("here it is"),
		ImageBlock(ImagePNG, tinyPNGB64),
	}}})
	if len(out) != 1 || out[0].Content != "here it is" {
		t.Fatalf("assistant message = %+v; the image must be ignored", out)
	}

	out = toOpenAIMessages("", []Message{{Role: RoleAssistant, Content: []ContentBlock{ImageBlock(ImagePNG, tinyPNGB64)}}})
	if len(out) != 1 || oaContentEmpty(out[0].Content) {
		t.Fatalf("image-only assistant turn must keep a placeholder: %+v", out)
	}
}

// TestOpenAIToolResultImageFollowsToolMessage: a tool_result's image cannot ride
// on the tool message (string content only), so it is re-attached as a user
// message immediately AFTER that tool message — text part still a string.
func TestOpenAIToolResultImageFollowsToolMessage(t *testing.T) {
	msgs := []Message{
		{Role: RoleAssistant, Content: []ContentBlock{
			{Type: BlockText, Text: "let me look"},
			{Type: BlockToolUse, ID: "c1", Name: "Screenshot", Input: []byte(`{}`)},
		}},
		{Role: RoleUser, Content: []ContentBlock{
			ToolResultBlocks("c1", []ContentBlock{TextBlock("here is the shot"), ImageBlock(ImagePNG, tinyPNGB64)}, false),
		}},
	}
	roles, contents := openAIContents(t, msgs)
	if len(roles) != 3 || roles[0] != "assistant" || roles[1] != "tool" || roles[2] != "user" {
		t.Fatalf("roles=%v, want [assistant tool user]", roles)
	}
	if got := string(contents[1]); got != `"here is the shot"` {
		t.Fatalf("tool content = %s, want the flattened text as a string", got)
	}
	if !strings.Contains(string(contents[2]), `data:image/png;base64,`+tinyPNGB64) {
		t.Fatalf("image user message missing the data URI: %s", contents[2])
	}
}

// TestSanitizeKeepsToolPairingWithImageResult: the sanitizer must not be
// confused by the injected user message — the tool_call/tool pairing still
// validates, and the image is preserved.
func TestSanitizeKeepsToolPairingWithImageResult(t *testing.T) {
	msgs := []Message{
		{Role: RoleAssistant, Content: []ContentBlock{
			{Type: BlockToolUse, ID: "c1", Name: "Screenshot", Input: []byte(`{}`)},
		}},
		{Role: RoleUser, Content: []ContentBlock{
			ToolResultBlocks("c1", []ContentBlock{TextBlock("shot"), ImageBlock(ImagePNG, tinyPNGB64)}, false),
		}},
	}
	oa := toOpenAIMessages("", msgs)
	got := sanitizeOpenAIMessages(oa, false)

	if len(got) != 3 {
		t.Fatalf("sanitize changed the shape: %+v", got)
	}
	if got[0].Role != "assistant" || len(got[0].ToolCalls) != 1 || got[0].ToolCalls[0].ID != "c1" {
		t.Fatalf("tool_call was dropped: %+v", got[0])
	}
	if got[1].Role != "tool" || got[1].ToolCallID != "c1" {
		t.Fatalf("tool message no longer directly answers the call: %+v", got[1])
	}
	if !strings.Contains(mustJSON(t, got[2].Content), "data:image/png;base64,") {
		t.Fatalf("image user message lost in sanitize: %+v", got[2])
	}
}

// An orphaned tool result is dropped, and it takes its synthetic image message
// with it: that message exists only to deliver the tool result's images, so
// leaving it behind would hand the model a stray picture with no cause.
func TestSanitizeDropsOrphanToolWithImage(t *testing.T) {
	msgs := []Message{
		{Role: RoleUser, Content: []ContentBlock{
			ToolResultBlocks("ghost", []ContentBlock{TextBlock("stale"), ImageBlock(ImagePNG, tinyPNGB64)}, false),
		}},
	}
	oa := toOpenAIMessages("", msgs)
	if len(oa) != 2 {
		t.Fatalf("setup: want tool message + image message, got %+v", oa)
	}
	got := sanitizeOpenAIMessages(oa, false)
	if len(got) != 0 {
		t.Fatalf("orphan tool result (and its image message) survived: %+v", got)
	}

	// A still-paired result keeps both: the pairing rule must not touch the
	// healthy case.
	paired := toOpenAIMessages("", []Message{
		{Role: RoleAssistant, Content: []ContentBlock{{Type: BlockToolUse, ID: "c1", Name: "Screenshot", Input: []byte(`{}`)}}},
		{Role: RoleUser, Content: []ContentBlock{
			ToolResultBlocks("c1", []ContentBlock{TextBlock("shot"), ImageBlock(ImagePNG, tinyPNGB64)}, false),
		}},
	})
	if got := sanitizeOpenAIMessages(paired, false); len(got) != 3 {
		t.Fatalf("paired result lost messages: %+v", got)
	}
}

// ---- OpenAI Responses ----

// responsesContents marshals through the Responses adapter's buildBody and
// returns each input item's raw `content`.
func responsesContents(t *testing.T, msgs []Message) []json.RawMessage {
	t.Helper()
	p := &openaiResponsesProvider{cfg: Config{Model: "gpt-4o"}}
	raw, err := p.buildBody(CompletionRequest{Messages: msgs}, false)
	if err != nil {
		t.Fatalf("buildBody: %v", err)
	}
	var body struct {
		Input []struct {
			Type    string          `json:"type"`
			Content json.RawMessage `json:"content"`
		} `json:"input"`
	}
	if err := json.Unmarshal(raw, &body); err != nil {
		t.Fatalf("decode body: %v (%s)", err, raw)
	}
	out := make([]json.RawMessage, 0, len(body.Input))
	for _, it := range body.Input {
		if it.Content != nil {
			out = append(out, it.Content)
		}
	}
	return out
}

// Text-only Responses input keeps the string content form.
func TestResponsesInputTextStaysStringContent(t *testing.T) {
	in := toResponsesInput([]Message{UserText("看图")})
	if len(in) != 1 {
		t.Fatalf("items=%+v", in)
	}
	if s, ok := in[0].Content.(string); !ok || s != "看图" {
		t.Fatalf("content = %#v, want string", in[0].Content)
	}
	if orContentEmpty(in[0].Content) {
		t.Fatalf("a text message must not count as empty content")
	}
	contents := responsesContents(t, []Message{UserText("hi")})
	if len(contents) != 1 || strings.TrimSpace(string(contents[0])) != `"hi"` {
		t.Fatalf("wire content = %s, want a JSON string", contents[0])
	}
}

// A Responses message with an image uses input_text/input_image, and
// input_image.image_url is a FLAT STRING (not the Chat Completions object).
func TestResponsesInputImageUsesFlatImageURL(t *testing.T) {
	msg := Message{Role: RoleUser, Content: []ContentBlock{TextBlock("看图"), ImageBlock(ImagePNG, tinyPNGB64)}}
	contents := responsesContents(t, []Message{msg})
	if len(contents) != 1 {
		t.Fatalf("contents=%s", contents)
	}
	var parts []struct {
		Type     string `json:"type"`
		Text     string `json:"text"`
		ImageURL string `json:"image_url"`
	}
	if err := json.Unmarshal(contents[0], &parts); err != nil {
		t.Fatalf("content is not the array form: %v (%s)", err, contents[0])
	}
	if len(parts) != 2 || parts[0].Type != "input_text" || parts[0].Text != "看图" {
		t.Fatalf("parts=%+v", parts)
	}
	if parts[1].Type != "input_image" {
		t.Fatalf("part type=%q, want input_image", parts[1].Type)
	}
	if want := "data:image/png;base64," + tinyPNGB64; parts[1].ImageURL != want {
		t.Fatalf("image_url=%q, want the flat data URI %q", parts[1].ImageURL, want)
	}
}

// Invalid image blocks are dropped in the Responses adapter too, and an empty
// part list must not produce an empty message.
func TestResponsesInputDropsInvalidImage(t *testing.T) {
	in := toResponsesInput([]Message{{Role: RoleUser, Content: []ContentBlock{
		ImageBlock(ImageMediaType("image/bmp"), tinyPNGB64),
		{Type: BlockImage},
	}}})
	if len(in) != 0 {
		t.Fatalf("malformed image produced an item: %+v", in)
	}
}

// A Responses tool_result's image cannot ride in `output` (string), so it
// follows as its own user message carrying the input_image part.
func TestResponsesToolResultImageFollowsOutput(t *testing.T) {
	in := toResponsesInput([]Message{
		{Role: RoleAssistant, Content: []ContentBlock{
			{Type: BlockToolUse, ID: "c1", Name: "Screenshot", Input: []byte(`{}`)},
		}},
		{Role: RoleUser, Content: []ContentBlock{
			ToolResultBlocks("c1", []ContentBlock{TextBlock("shot"), ImageBlock(ImagePNG, tinyPNGB64)}, false),
		}},
	})
	if len(in) != 3 {
		t.Fatalf("items=%d: %+v", len(in), in)
	}
	if in[1].Type != "function_call_output" || in[1].CallID != "c1" || in[1].Output != "shot" {
		t.Fatalf("item1=%+v", in[1])
	}
	if in[2].Role != "user" {
		t.Fatalf("item2 role=%q, want user carrying the image", in[2].Role)
	}
	if !strings.Contains(mustJSON(t, in[2].Content), "data:image/png;base64,") {
		t.Fatalf("item2 has no image: %s", mustJSON(t, in[2].Content))
	}
	// The output item must keep its plain string `output`.
	raw := mustJSON(t, in[1])
	if !strings.Contains(raw, `"output":"shot"`) {
		t.Fatalf("output shape changed: %s", raw)
	}
}

// orContentEmpty drives the sanitizing/placeholder paths, so pin its semantics.
func TestORContentEmptySemantics(t *testing.T) {
	if !orContentEmpty(nil) || !orContentEmpty("") {
		t.Fatalf("nil and empty string must count as empty")
	}
	if orContentEmpty("x") {
		t.Fatalf("non-empty string must not count as empty")
	}
	if orContentEmpty([]orContentPart{{Type: "input_image"}}) {
		t.Fatalf("a part array is content")
	}
}
