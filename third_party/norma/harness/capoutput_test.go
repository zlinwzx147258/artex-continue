package harness

import (
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/tool"
)

// The global post-tool net caps an oversized text block regardless of the tool.
func TestCapOutputCapsOversizedTextBlock(t *testing.T) {
	tc := &tool.ToolContext{MaxOutputChars: 100} // no OutputDir → head+tail truncation
	long := strings.Repeat("z", 5000)
	res := tool.Result{Content: []llm.ContentBlock{llm.TextBlock(long)}}

	out := capOutput(tc, res)
	got := out.Content[0].Text
	if len(got) >= 5000 || !strings.Contains(got, "characters truncated]") {
		t.Fatalf("capOutput did not cap oversized block: len=%d", len(got))
	}
}

// Output already within budget is passed through untouched.
func TestCapOutputLeavesSmallOutputIntact(t *testing.T) {
	tc := &tool.ToolContext{MaxOutputChars: 100}
	res := tool.Result{Content: []llm.ContentBlock{llm.TextBlock("fine")}}

	if out := capOutput(tc, res); out.Content[0].Text != "fine" {
		t.Fatalf("small output changed: %q", out.Content[0].Text)
	}
}

// Output a tool already captured (carries the spill marker) is not re-processed,
// so the net never double-truncates.
func TestCapOutputIdempotentOnAlreadyCaptured(t *testing.T) {
	tc := &tool.ToolContext{MaxOutputChars: 100}
	pre := strings.Repeat("a", 100) + "\n\n... <persisted-output>[Output too large: full 9999 bytes ... saved to x.txt </persisted-output>"
	res := tool.Result{Content: []llm.ContentBlock{llm.TextBlock(pre)}}

	if out := capOutput(tc, res); out.Content[0].Text != pre {
		t.Fatalf("capOutput re-processed already-captured output")
	}
}

// The invariant M4 asserted for task F9: an image block passes the output cap
// byte for byte. A half-truncated base64 is the worst possible outcome here — the
// provider answers with an opaque 400 and nothing names the tool that caused it —
// so this is pinned at the choke point itself, with a budget far below the image.
func TestCapOutputLeavesImageUntouched(t *testing.T) {
	// A payload big enough that clipping it would be unmistakable.
	data := strings.Repeat("QUJDRA", 4000)
	img := llm.ImageBlock(llm.ImagePNG, data)
	caption := "[image shot.png · image/png · 24000 bytes]"
	res := tool.Result{Content: []llm.ContentBlock{llm.TextBlock(caption), img}}

	// A 10-char budget: small enough to bite if the loop ever saw the image.
	out := capOutput(&tool.ToolContext{MaxOutputChars: 10}, res)

	if len(out.Content) != 2 {
		t.Fatalf("capOutput changed the block count: %d", len(out.Content))
	}
	got := out.Content[1]
	if got.Type != llm.BlockImage {
		t.Fatalf("block 1 is no longer an image: %q", got.Type)
	}
	if got.Data != data {
		t.Fatalf("image payload was altered by the cap (len %d -> %d)", len(data), len(got.Data))
	}
	if got.MediaType != llm.ImagePNG {
		t.Fatalf("media type changed: %q", got.MediaType)
	}
	// It must still be decodable as base64, i.e. a whole number of quartets.
	if len(got.Data)%4 != 0 {
		t.Fatalf("image data is not a valid base64 length: %d", len(got.Data))
	}
}

// The caption is text, so it is still capped — the image's presence must not
// exempt the text beside it from the context budget.
func TestCapOutputStillCapsTextBesideImage(t *testing.T) {
	img := llm.ImageBlock(llm.ImagePNG, "QUJDRA==")
	res := tool.Result{Content: []llm.ContentBlock{
		llm.TextBlock(strings.Repeat("z", 5000)),
		img,
	}}

	out := capOutput(&tool.ToolContext{MaxOutputChars: 100}, res)
	if !strings.Contains(out.Content[0].Text, "characters truncated]") {
		t.Fatalf("text beside an image escaped the cap: len=%d", len(out.Content[0].Text))
	}
	if out.Content[1].Data != img.Data {
		t.Fatal("image altered while its sibling text was capped")
	}
}

// An image nested inside a tool_result block — how a tool actually delivers one —
// must survive too.
func TestCapOutputLeavesNestedImageUntouched(t *testing.T) {
	data := strings.Repeat("EFGHI", 3000)
	nested := llm.ToolResultBlocks("call-1", []llm.ContentBlock{
		llm.TextBlock("[image a.png]"),
		llm.ImageBlock(llm.ImageJPEG, data),
	}, false)

	out := capOutput(&tool.ToolContext{MaxOutputChars: 10}, tool.Result{Content: []llm.ContentBlock{nested}})
	inner := out.Content[0].Content
	if len(inner) != 2 || inner[1].Type != llm.BlockImage {
		t.Fatalf("nested image block lost: %+v", out.Content)
	}
	if inner[1].Data != data {
		t.Fatal("nested image payload was altered by the cap")
	}
}

// Text-only results must be byte-for-byte unchanged: the fingerprint guard exists
// to protect images, and must not perturb the overwhelmingly common path.
func TestCapOutputTextOnlyIsByteIdentical(t *testing.T) {
	tc := &tool.ToolContext{MaxOutputChars: 100}
	long := strings.Repeat("z", 5000)

	// Old behaviour, computed independently: head+tail truncation, whose notice
	// reports len-max dropped characters between a half-budget head and tail.
	want := long[:50] + "\n\n... [4900 characters truncated] ...\n\n" + long[4950:]

	got := capOutput(tc, tool.Result{Content: []llm.ContentBlock{llm.TextBlock(long)}}).Content[0].Text
	if got != want {
		t.Fatalf("text-only capping changed:\n got %q\nwant %q", got, want)
	}
}
