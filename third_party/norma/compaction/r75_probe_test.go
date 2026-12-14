package compaction

import (
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// R75 probe 1: microCompact must be idempotent when images are preserved.
// If clearedBody reported a change on the already-cleared-with-images form,
// `changed` would be true on every turn while reclaiming nothing.
func TestR75MicroCompactIdempotentWithImages(t *testing.T) {
	c := New(Config{ContextWindow: 40000, MaxOutputTokens: 8000}, nil)
	msgs := manyImageReadPairs(microKeepRecent + 3)
	one, ch1 := c.microCompact(msgs)
	if !ch1 {
		t.Fatal("first pass reported no change")
	}
	two, ch2 := c.microCompact(one)
	if ch2 {
		t.Fatalf("second pass still reports changed=true on an already-cleared array — changed lies")
	}
	if len(two) != len(one) {
		t.Fatalf("second pass altered the array: %d -> %d", len(one), len(two))
	}
}

// R75 probe 2: a tool_result holding ONLY an image (no text at all) must still
// end up as marker+image, and never as marker-only (which would drop pixels).
func TestR75ImageOnlyResultKeepsPixels(t *testing.T) {
	got, ok := clearedBody([]llm.ContentBlock{llm.ImageBlock(llm.ImagePNG, "ONLYIMG")})
	if !ok {
		t.Fatal("image-only result reported no change")
	}
	if len(got) != 2 || got[0].Text != microClearedMessage || got[1].Data != "ONLYIMG" {
		t.Fatalf("image-only result wrong shape: %+v", got)
	}
}

// R75 probe 3: the marker must remain the FIRST block so any adapter that
// flattens text still sees the same prefix as the pre-F119 behaviour.
func TestR75MarkerStaysFirst(t *testing.T) {
	got, _ := clearedBody([]llm.ContentBlock{
		llm.ImageBlock(llm.ImagePNG, "A"),
		llm.TextBlock("caption after image"),
	})
	if got[0].Type != llm.BlockText || got[0].Text != microClearedMessage {
		t.Fatalf("marker is not first: %+v", got)
	}
}
