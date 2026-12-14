package compaction

import (
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// An image block must be charged a non-zero, conservative cost. Charged zero it
// is invisible to compaction, which then fires too late and lets the request
// overflow the context window (M4 defect 3).
func TestBlockCharsChargesImage(t *testing.T) {
	img := llm.ImageBlock(llm.ImagePNG, "aGVsbG8=")

	got := blockChars(img)
	if got <= 0 {
		t.Fatalf("image block charged %d chars, want > 0", got)
	}
	if want := imageTokenCost * 4; got != want {
		t.Fatalf("image block charged %d chars, want %d (~%d tokens)", got, want, imageTokenCost)
	}

	// EstimateTokens divides chars by 4, so the estimate must land on the
	// documented per-image token cost.
	tok := EstimateTokens([]llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{img}}})
	if tok != imageTokenCost {
		t.Fatalf("estimated %d tokens for one image, want %d", tok, imageTokenCost)
	}
}

// The charge must stay flat in payload size: an image's token cost is roughly
// independent of its bytes, so scaling with base64 length would overstate a
// large image (1.4 chars/token) by orders of magnitude and trip compaction
// constantly.
func TestBlockCharsImageCostIsFlatInPayload(t *testing.T) {
	small := llm.ImageBlock(llm.ImagePNG, "aGVsbG8=")
	large := llm.ImageBlock(llm.ImagePNG, strings.Repeat("QUJDRA", 400000)) // ~2.4MB of base64

	if blockChars(large) != blockChars(small) {
		t.Fatalf("image cost scaled with payload: %d vs %d", blockChars(large), blockChars(small))
	}
}

// A tool result carrying an image must inherit the cost, or a Read of a picture
// would still be free.
func TestBlockCharsCountsImageNestedInToolResult(t *testing.T) {
	img := llm.ImageBlock(llm.ImagePNG, "aGVsbG8=")
	tr := llm.ContentBlock{
		Type:    llm.BlockToolResult,
		Content: []llm.ContentBlock{llm.TextBlock("caption"), img},
	}

	if got, want := blockChars(tr), len("caption")+imageTokenCost*4; got != want {
		t.Fatalf("tool result charged %d chars, want %d (caption + image)", got, want)
	}
}
