package llm

import (
	"encoding/json"
	"testing"
)

// F89: a tool_result's images used to be emitted as their own user item
// immediately after the function_call_output, BEFORE any text that followed the
// tool_result in the same source message. The provider then saw two user turns —
// [image] then ["caption"] — so the picture arrived before its caption.
//
// They must travel in ONE user message, in source order.

// contentParts decodes an item's content back to parts for assertions.
func contentParts(t *testing.T, it orInputItem) []orContentPart {
	t.Helper()
	raw, err := json.Marshal(it.Content)
	if err != nil {
		t.Fatalf("marshal content: %v", err)
	}
	var parts []orContentPart
	if err := json.Unmarshal(raw, &parts); err != nil {
		t.Fatalf("decode content %s: %v", raw, err)
	}
	return parts
}

func TestF89ResponsesToolResultImageKeepsSourceOrder(t *testing.T) {
	img := ImageBlock(ImageMediaType("image/png"), "iVBORw0KGgo=")
	msgs := []Message{
		UserText("read shot.png and tell me"),
		{Role: RoleAssistant, Content: []ContentBlock{
			{Type: BlockToolUse, ID: "c1", Name: "Read", Input: []byte(`{"path":"shot.png"}`)},
		}},
		// One user message: the tool result carrying the image, then its caption.
		{Role: RoleUser, Content: []ContentBlock{
			ToolResultBlocks("c1", []ContentBlock{TextBlock("shot.png"), img}, false),
			TextBlock("caption AFTER the tool result"),
		}},
	}

	in := toResponsesInput(msgs)

	// Locate the function_call_output and assert the image + caption landed in a
	// SINGLE user item that comes after it.
	outIdx := -1
	for i, it := range in {
		if it.Type == "function_call_output" {
			outIdx = i
		}
	}
	if outIdx < 0 {
		t.Fatalf("no function_call_output in %+v", in)
	}
	userItems := 0
	for _, it := range in {
		if it.Role == "user" {
			userItems++
		}
	}
	// The first user text + one combined user message. A separate image item
	// would make this three.
	if userItems != 2 {
		t.Fatalf("user items=%d, want 2 (image and caption must share one message): %+v", userItems, in)
	}

	last := in[len(in)-1]
	if last.Role != "user" {
		t.Fatalf("last item is %+v, want the user message carrying image + caption", last)
	}
	parts := contentParts(t, last)
	if len(parts) != 2 {
		t.Fatalf("parts=%d, want 2 (image + caption): %+v", len(parts), parts)
	}
	// Source order: the image block precedes the text block in the tool_result's
	// message, so the image part comes first.
	if parts[0].Type != "input_image" {
		t.Fatalf("parts[0]=%+v, want the input_image first (source order)", parts[0])
	}
	if parts[1].Type != "input_text" || parts[1].Text != "caption AFTER the tool result" {
		t.Fatalf("parts[1]=%+v, want the caption text after the image", parts[1])
	}
}

// The common case — a tool result with an image and NO following text — still
// needs its own user message: function_call_output's output is a string and
// cannot carry the image.
func TestF89ResponsesToolResultImageWithoutText(t *testing.T) {
	img := ImageBlock(ImageMediaType("image/png"), "iVBORw0KGgo=")
	msgs := []Message{
		UserText("hi"),
		{Role: RoleAssistant, Content: []ContentBlock{
			{Type: BlockToolUse, ID: "c1", Name: "Read", Input: []byte(`{}`)},
		}},
		{Role: RoleUser, Content: []ContentBlock{ToolResultBlocks("c1", []ContentBlock{img}, false)}},
	}
	in := toResponsesInput(msgs)
	last := in[len(in)-1]
	if last.Role != "user" {
		t.Fatalf("last item=%+v, want a user message carrying the image", last)
	}
	parts := contentParts(t, last)
	if len(parts) != 1 || parts[0].Type != "input_image" {
		t.Fatalf("parts=%+v, want a single input_image", parts)
	}
}

// Text-only turns must keep the plain string form: several compatible gateways
// reject the part array outright.
func TestF89ResponsesTextOnlyStaysString(t *testing.T) {
	in := toResponsesInput([]Message{UserText("plain")})
	if len(in) != 1 {
		t.Fatalf("items=%d, want 1", len(in))
	}
	if s, ok := in[0].Content.(string); !ok || s != "plain" {
		t.Fatalf("content=%#v, want the plain string \"plain\"", in[0].Content)
	}
}
