package llmpool

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// blocksLen feeds estimateTokens, which decides whether a member's context
// window can hold the request. An image carries no Text/Thinking, so it used to
// count zero — a request made mostly of screenshots looked small and would be
// routed to a member that cannot hold it.
func TestBlocksLenChargesImage(t *testing.T) {
	img := llm.ImageBlock(llm.ImagePNG, base64.StdEncoding.EncodeToString([]byte("fake png bytes")))
	got := blocksLen([]llm.ContentBlock{img})
	if got != imageTokenCost*4 {
		t.Fatalf("blocksLen(image)=%d, want %d", got, imageTokenCost*4)
	}
	// Nested in a tool result — the shape Read produces.
	tr := llm.ToolResultBlocks("t1", []llm.ContentBlock{img}, false)
	if got := blocksLen([]llm.ContentBlock{tr}); got != imageTokenCost*4 {
		t.Fatalf("blocksLen(nested image)=%d, want %d", got, imageTokenCost*4)
	}
}

// The sizing must not use base64 length: at ~1.4 chars/token it overstates one
// image ~1000x and would skip every member. Same cost at any payload size.
func TestBlocksLenImageCostIsPayloadIndependent(t *testing.T) {
	small := llm.ImageBlock(llm.ImagePNG, "aGk=")
	large := llm.ImageBlock(llm.ImagePNG, strings.Repeat("A", 400000))
	if a, b := blocksLen([]llm.ContentBlock{small}), blocksLen([]llm.ContentBlock{large}); a != b {
		t.Fatalf("image charged by payload size: small=%d large=%d", a, b)
	}
}

// Iron rule: text-only sizing is unchanged, so provider selection for every
// existing request keeps its previous outcome.
func TestBlocksLenTextOnlyUnchanged(t *testing.T) {
	blocks := []llm.ContentBlock{llm.TextBlock("abc"), {Type: llm.BlockToolUse, Name: "Read", Input: []byte("de")}}
	if got, want := blocksLen(blocks), 3+4+2; got != want {
		t.Fatalf("blocksLen(text-only)=%d, want %d", got, want)
	}
}
