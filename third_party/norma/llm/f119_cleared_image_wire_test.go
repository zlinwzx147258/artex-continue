package llm

import (
	"encoding/json"
	"strings"
	"testing"
)

// clearedImageResult is the shape the built-in compactor now produces for a stale
// Read of a picture: the cleared marker plus the image block, still inside the
// tool_result. The three adapters must each carry it — a shape that only one
// adapter understands would mean the fix works on one provider and silently
// loses pixels on the others.
func clearedImageResult(id string) Message {
	return Message{Role: RoleUser, Content: []ContentBlock{
		ToolResultBlocks(id, []ContentBlock{
			TextBlock("[Old tool result content cleared]"),
			ImageBlock(ImagePNG, tinyPNGB64),
		}, false),
	}}
}

func withToolUse(id string) Message {
	return Message{Role: RoleAssistant, Content: []ContentBlock{
		{Type: BlockToolUse, ID: id, Name: "Read", Input: []byte(`{"file_path":"a.png"}`)},
	}}
}

// TestClearedImageResultSerializesAnthropic — Anthropic nests the pixels in
// tool_result.content, so the image must survive as a base64 image block.
func TestClearedImageResultSerializesAnthropic(t *testing.T) {
	p := &anthropicProvider{cfg: Config{Model: "claude-3-5-sonnet"}}
	raw, err := p.buildBody(CompletionRequest{Messages: []Message{
		withToolUse("t1"), clearedImageResult("t1"),
	}}, false)
	if err != nil {
		t.Fatalf("buildBody: %v", err)
	}
	body := string(raw)
	if !strings.Contains(body, "Old tool result content cleared") {
		t.Fatalf("cleared marker missing from the request:\n%s", body)
	}
	if !strings.Contains(body, tinyPNGB64) {
		t.Fatalf("the preserved image did not reach the wire — pixels were lost:\n%s", body)
	}
}

// TestClearedImageResultSerializesOpenAI — Chat Completions takes a string for a
// tool message, so the image must be re-attached as a synthetic user message
// (ImageForToolCall); if that re-attachment broke, the pixels would vanish here
// while looking fine on Anthropic.
func TestClearedImageResultSerializesOpenAI(t *testing.T) {
	_, contents := openAIContents(t, []Message{withToolUse("t1"), clearedImageResult("t1")})
	found := false
	for _, c := range contents {
		if strings.Contains(string(c), "data:image/png;base64,"+tinyPNGB64) {
			found = true
		}
	}
	if !found {
		t.Fatalf("OpenAI request carries no image for the cleared tool result: %v", contents)
	}
}

// TestClearedImageResultSerializesResponses — the Responses adapter merges the
// image into the tool-call's own user item; the base64 must appear flattened.
func TestClearedImageResultSerializesResponses(t *testing.T) {
	p := &openaiResponsesProvider{cfg: Config{Model: "gpt-4o"}}
	raw, err := p.buildBody(CompletionRequest{Messages: []Message{
		withToolUse("t1"), clearedImageResult("t1"),
	}}, false)
	if err != nil {
		t.Fatalf("buildBody: %v", err)
	}
	if !strings.Contains(string(raw), tinyPNGB64) {
		t.Fatalf("Responses request carries no image for the cleared tool result:\n%s", raw)
	}
}

// TestClearedImageResultKeepsToolPairing — the marker+image must stay inside the
// tool_result so PairToolBlocks still sees the exchange as complete. Hoisting the
// image into its own message would orphan the tool_use and make strict gateways
// reject the request with a 400.
func TestClearedImageResultKeepsToolPairing(t *testing.T) {
	msgs := []Message{withToolUse("t1"), clearedImageResult("t1")}
	out := PairToolBlocks(msgs)
	if len(out) != 2 {
		t.Fatalf("pairing dropped a message: got %d of 2", len(out))
	}
	var sawResult bool
	for _, m := range out {
		for _, b := range m.Content {
			if b.Type == BlockToolResult && b.ToolUseID == "t1" {
				sawResult = true
				var imgs int
				for _, cb := range b.Content {
					if cb.Type == BlockImage {
						imgs++
					}
				}
				if imgs != 1 {
					t.Fatalf("tool_result carries %d images, want 1", imgs)
				}
			}
		}
	}
	if !sawResult {
		t.Fatal("tool_result was dropped by pairing")
	}
	// And the JSON round-trip must not silently drop the image either.
	raw, err := json.Marshal(clearedImageResult("t1"))
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), tinyPNGB64) {
		t.Fatal("image lost in tool_result JSON round-trip")
	}
}
