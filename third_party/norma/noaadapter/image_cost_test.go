package noaadapter

import (
	"encoding/base64"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// M4 defect 2: estimateMessages is the primary budget path once noa takes over
// context construction, and it charged an image zero. An image has no Text to
// measure, so the view looked small while the provider counted ~1600 tokens for
// it — the request overflows before anything compresses.
func TestEstimateMessagesChargesImage(t *testing.T) {
	img := llm.ImageBlock(llm.ImagePNG, base64.StdEncoding.EncodeToString([]byte("fake png bytes")))
	got := estimateMessages([]llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{img}}})
	if got != imageTokenCost {
		t.Fatalf("estimateMessages(image)=%d, want %d", got, imageTokenCost)
	}
}

// A tool result carrying an image (Read on a PNG) is the real-world shape.
func TestEstimateMessagesChargesNestedImage(t *testing.T) {
	img := llm.ImageBlock(llm.ImagePNG, "aGk=")
	tr := llm.ToolResultBlocks("t1", []llm.ContentBlock{llm.TextBlock("ab"), img}, false)
	got := estimateMessages([]llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{tr}}})
	// 2 text chars / 4 == 0, plus the full image charge.
	if got != imageTokenCost {
		t.Fatalf("estimateMessages(nested image)=%d, want %d", got, imageTokenCost)
	}
}

// The cost must NOT be derived from base64 length: that is ~1.4 chars per
// token, so a real screenshot would be overstated ~1000x and compress every
// turn. Ten times the payload must cost exactly the same.
func TestImageCostIndependentOfPayloadSize(t *testing.T) {
	small := llm.ImageBlock(llm.ImagePNG, base64.StdEncoding.EncodeToString([]byte("x")))
	large := llm.ImageBlock(llm.ImagePNG, strings.Repeat("A", 400000)) // ~300 KB decoded
	a := estimateMessages([]llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{small}}})
	b := estimateMessages([]llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{large}}})
	if a != imageTokenCost || b != imageTokenCost {
		t.Fatalf("image charged by payload size: small=%d large=%d, want both %d", a, b, imageTokenCost)
	}
}

// Iron rule: text-only sizing is byte-for-byte the previous behaviour.
func TestEstimateMessagesTextOnlyUnchanged(t *testing.T) {
	msgs := []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock(strings.Repeat("a", 400))}},
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, Name: "Read", Input: []byte(strings.Repeat("b", 400))}}},
	}
	if got, want := estimateMessages(msgs), 200; got != want {
		t.Fatalf("estimateMessages(text-only)=%d, want %d", got, want)
	}
}
