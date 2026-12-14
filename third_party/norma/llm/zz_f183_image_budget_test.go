package llm

import (
	"encoding/base64"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// F183 — per-request image budget (R138 P2).
//
// R138 measured one request carrying 16 images = 96 MiB decoded / 106.7 MiB of
// base64 body, with no total gate at all. These tests pin the gate that now
// exists, at the boundary, with the artifact R138 measured, plus the two failure
// directions that must NOT happen: refusing a normal multimodal turn, and losing
// a picture without saying so.

// imgB64 builds a base64 image payload of exactly size DECODED bytes whose
// decoded length really is `size` (the gate prices the base64 string, so a
// fixture whose padding disagrees with its length would test the wrong thing).
func imgB64(t *testing.T, size int) string {
	t.Helper()
	raw := make([]byte, size)
	for i := range raw {
		raw[i] = byte(i)
	}
	return base64.StdEncoding.EncodeToString(raw)
}

// oneImageMsg is one user turn carrying n images of `each` decoded bytes.
func imagesMsg(t *testing.T, n, each int) Message {
	t.Helper()
	blocks := make([]ContentBlock, 0, n+1)
	blocks = append(blocks, TextBlock("看图"))
	for i := 0; i < n; i++ {
		blocks = append(blocks, ImageBlock(ImagePNG, imgB64(t, each)))
	}
	return Message{Role: RoleUser, Content: blocks}
}

// countImages counts image blocks in a message tree.
func countImages(msgs []Message) int {
	var walk func([]ContentBlock) int
	walk = func(bs []ContentBlock) int {
		n := 0
		for _, b := range bs {
			if b.Type == BlockImage {
				n++
			}
			n += walk(b.Content)
		}
		return n
	}
	n := 0
	for _, m := range msgs {
		n += walk(m.Content)
	}
	return n
}

// RED then GREEN: the artifact R138 measured — 16 images x 6 MiB = 96 MiB decoded
// — must not reach the wire unshrunk. Before the gate this body was assembled and
// sent as-is; the assertion is on the marshalled bytes each adapter produces,
// because that is the request body the provider (and every failover retry)
// receives.
func TestF183R138SixteenImagesAreBoundedOnTheWire(t *testing.T) {
	const n, each = 16, 6 << 20 // 96 MiB decoded = the R138 finding
	msgs := []Message{imagesMsg(t, n, each)}

	for _, format := range []Format{FormatAnthropic, FormatOpenAI, FormatOpenAIResponses} {
		t.Run(string(format), func(t *testing.T) {
			prov, err := NewProvider(Config{Format: format, Model: "m", APIKey: "k", BaseURL: "http://127.0.0.1:1"})
			if err != nil {
				t.Fatalf("NewProvider: %v", err)
			}
			var body []byte
			switch p := prov.(type) {
			case *anthropicProvider:
				body, err = p.buildBody(CompletionRequest{Messages: msgs}, true)
			case *openaiProvider:
				body, err = p.buildBody(CompletionRequest{Messages: msgs}, true)
			case *openaiResponsesProvider:
				body, err = p.buildBody(CompletionRequest{Messages: msgs}, true)
			default:
				t.Fatalf("unexpected provider %T", prov)
			}
			if err != nil {
				t.Fatalf("buildBody: %v", err)
			}
			// The wire allowance: 16 MiB decoded is 21.3 MiB of base64; anything
			// near the 128 MiB of base64 the raw 96 MiB would produce means the
			// gate did not run.
			if len(body) > 32<<20 {
				t.Fatalf("request body is %d bytes (%.1f MiB) — the per-request image budget did not bound it",
					len(body), float64(len(body))/(1<<20))
			}
			// And it must be bounded by OMITTING images with a notice, not by
			// silently truncating base64: every omitted image says so in text.
			if !strings.Contains(string(body), "image not sent") {
				t.Fatalf("body lost images without the required notice")
			}
			t.Logf("%s: 96 MiB decoded → request body %.1f MiB, notice present", format, float64(len(body))/(1<<20))
		})
	}
}

// The byte limit is exact: 16 MiB decoded passes, one byte more does not.
// Boundary in the direction that matters — the gate may not round up.
func TestF183ImageBytesBoundaryExact(t *testing.T) {
	// One image of exactly MaxRequestImageBytes: allowed.
	atLimit := []Message{imagesMsg(t, 1, MaxRequestImageBytes)}
	if got := countImages(BudgetImages(atLimit)); got != 1 {
		t.Fatalf("an image of exactly %d bytes must be kept, kept %d", MaxRequestImageBytes, got)
	}
	// One image one byte over: omitted.
	over := []Message{imagesMsg(t, 1, MaxRequestImageBytes+1)}
	if got := countImages(BudgetImages(over)); got != 0 {
		t.Fatalf("an image of %d bytes (limit+1) must be omitted, kept %d", MaxRequestImageBytes+1, got)
	}
	// Two images that sum to exactly the limit: both kept (see next test for the
	// +1 variant).
	half := MaxRequestImageBytes / 2
	two := []Message{imagesMsg(t, 2, half)}
	if got := countImages(BudgetImages(two)); got != 2 {
		t.Fatalf("2 x %d bytes = exactly the limit must both be kept, kept %d", half, got)
	}
	sum := []Message{imagesMsg(t, 2, half), imagesMsg(t, 1, 1)}
	if got := countImages(BudgetImages(sum)); got != 2 {
		t.Fatalf("2 x %d + 1 byte exceeds the limit: expected 2 kept, got %d", half, got)
	}
}

// The count limit is exact at MaxRequestImages, and a pile of tiny images — which
// pass the byte limit easily — is still bounded, because what they cost is
// context, not bytes.
func TestF183ImageCountBoundaryExact(t *testing.T) {
	tiny := 1024
	atLimit := []Message{imagesMsg(t, MaxRequestImages, tiny)}
	if got := countImages(BudgetImages(atLimit)); got != MaxRequestImages {
		t.Fatalf("%d tiny images must all be kept, kept %d", MaxRequestImages, got)
	}
	over := []Message{imagesMsg(t, MaxRequestImages+1, tiny)}
	got := countImages(BudgetImages(over))
	if got != MaxRequestImages {
		t.Fatalf("%d tiny images (limit+1) must yield %d, got %d", MaxRequestImages+1, MaxRequestImages, got)
	}
	// The dropped one is reported, not vanished.
	joined := flattenAllText(BudgetImages(over))
	if !strings.Contains(joined, "image not sent") {
		t.Fatal("the over-count image was dropped without a notice")
	}
}

// 防误杀 (must not refuse a real multimodal turn): a normal 2-image turn of 2 MiB
// each — 4 MiB decoded, far inside both limits — passes through untouched, and
// the pixel bytes are byte-identical (no re-encoding, no budget-driven loss).
func TestF183NormalSmallMultimodalTurnPassesUnchanged(t *testing.T) {
	msgs := []Message{imagesMsg(t, 2, 2<<20)}
	out := BudgetImages(msgs)
	if len(out) != len(msgs) || countImages(out) != 2 {
		t.Fatalf("2 x 2 MiB must pass unchanged, got %d images", countImages(out))
	}
	// Unchanged means the SAME slice — the gate must not copy when nothing is
	// dropped (the history is re-sent every turn).
	if &out[0] != &msgs[0] {
		t.Fatal("a passing request must not be rebuilt")
	}
	// And the base64 payload is identical, byte for byte.
	before := msgs[0].Content[1].Data
	after := out[0].Content[1].Data
	if before != after {
		t.Fatal("image data must not be altered by the budget")
	}
	// Also at the adapter level: this is the case the user reports as broken if
	// the gate is too aggressive.
	prov, err := NewProvider(Config{Format: FormatAnthropic, Model: "m", APIKey: "k", BaseURL: "http://127.0.0.1:1"})
	if err != nil {
		t.Fatalf("NewProvider: %v", err)
	}
	body, err := prov.(*anthropicProvider).buildBody(CompletionRequest{Messages: msgs}, true)
	if err != nil {
		t.Fatalf("buildBody: %v", err)
	}
	if strings.Contains(string(body), "image not sent") {
		t.Fatal("a 4 MiB request must not trigger the budget")
	}
	var probe struct {
		Messages []struct {
			Content []struct {
				Type string `json:"type"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal(body, &probe); err != nil {
		t.Fatalf("body is not valid JSON: %v", err)
	}
	imgs := 0
	for _, b := range probe.Messages[0].Content {
		if b.Type == "image" {
			imgs++
		}
	}
	if imgs != 2 {
		t.Fatalf("both images must reach the wire, got %d", imgs)
	}
}

// Newest-first, first-fit: the current turn's picture survives, an older one is
// the one omitted. This is the selection rule stated as a test, because the
// alternative (drop whatever is oldest / keep whatever is smallest) changes which
// picture the user gets an answer about.
func TestF183NewestImagesWinWhenOverBudget(t *testing.T) {
	const n = MaxRequestImages + 1
	msgs := []Message{imagesMsg(t, n, 1024)}
	out := BudgetImages(msgs)
	kept := 0
	var omitted []int
	for i, b := range out[0].Content {
		switch b.Type {
		case BlockImage:
			kept++
		case BlockText:
			if strings.Contains(b.Text, "image not sent") {
				omitted = append(omitted, i)
			}
		}
	}
	if kept != MaxRequestImages || len(omitted) != 1 {
		t.Fatalf("expected %d kept / 1 omitted, got %d kept / %d omitted", MaxRequestImages, kept, len(omitted))
	}
	// Content[0] is the caption; images start at 1. The omitted slot must be the
	// OLDEST image (index 1), i.e. the newest n-1 were preserved.
	if omitted[0] != 1 {
		t.Fatalf("the oldest image (block 1) must be the one omitted, omitted %d", omitted[0])
	}
}

// The caller's history must never be mutated: the gate writes to a request-local
// copy, because the same history is re-sent on the next turn and a mutation would
// permanently destroy pixels the user could otherwise recover by shrinking other
// images.
func TestF183BudgetDoesNotMutateHistory(t *testing.T) {
	msgs := []Message{imagesMsg(t, MaxRequestImages+1, 1024)}
	original := msgs[0].Content[1].Data
	_ = BudgetImages(msgs)
	if countImages(msgs) != MaxRequestImages+1 {
		t.Fatalf("BudgetImages mutated the caller's history: now %d images", countImages(msgs))
	}
	if msgs[0].Content[1].Data != original {
		t.Fatal("BudgetImages overwrote an image's data in the caller's history")
	}
}

// Images nested inside a tool_result (a Read returning a picture) count against
// the same budget and are replaced in place — the nesting must not be a bypass.
func TestF183NestedToolResultImagesAreBounded(t *testing.T) {
	inner := make([]ContentBlock, 0, MaxRequestImages+1)
	inner = append(inner, TextBlock("caption"))
	for i := 0; i < MaxRequestImages+1; i++ {
		inner = append(inner, ImageBlock(ImagePNG, imgB64(t, 1024)))
	}
	msgs := []Message{
		{Role: RoleUser, Content: []ContentBlock{TextBlock("read it")}},
		{Role: RoleAssistant, Content: []ContentBlock{{Type: BlockToolUse, ID: "c1", Name: "Read", Input: json.RawMessage(`{}`)}}},
		{Role: RoleUser, Content: []ContentBlock{ToolResultBlocks("c1", inner, false)}},
	}
	if got := countImages(msgs); got != MaxRequestImages+1 {
		t.Fatalf("fixture has %d images", got)
	}
	out := BudgetImages(msgs)
	if got := countImages(out); got != MaxRequestImages {
		t.Fatalf("nested images must be bounded too: got %d, want %d", got, MaxRequestImages)
	}
	if !strings.Contains(flattenAllText(out), "image not sent") {
		t.Fatal("a nested omission must still be announced")
	}
	// The tool_result block itself must survive so tool_use/tool_result pairing
	// stays intact (a dropped result would make the history unpaired).
	if out[2].Content[0].Type != BlockToolResult {
		t.Fatal("the tool_result block was destroyed instead of rewritten")
	}
}

// Blocks every adapter drops anyway (no data / unsupported media type) must not
// consume budget: they cost nothing on the wire, so charging for them would
// refuse real images for no reason.
func TestF183UnsendableImagesCostNoBudget(t *testing.T) {
	blocks := []ContentBlock{TextBlock("x")}
	for i := 0; i < MaxRequestImages+5; i++ {
		blocks = append(blocks, ImageBlock(ImageMediaType("image/tiff"), imgB64(t, 4096)))
	}
	for i := 0; i < 3; i++ {
		blocks = append(blocks, ImageBlock(ImagePNG, imgB64(t, 4096)))
	}
	msgs := []Message{{Role: RoleUser, Content: blocks}}
	out := BudgetImages(msgs)
	if &out[0] != &msgs[0] {
		t.Fatal("unsendable blocks must not trigger the budget for sendable images")
	}
}

func flattenAllText(msgs []Message) string {
	var b strings.Builder
	var walk func([]ContentBlock)
	walk = func(bs []ContentBlock) {
		for _, x := range bs {
			switch x.Type {
			case BlockText:
				b.WriteString(x.Text)
				b.WriteString("\n")
			default:
				walk(x.Content)
			}
		}
	}
	for _, m := range msgs {
		walk(m.Content)
	}
	return b.String()
}

// The notice has to be actionable: it names the limits and says the pixels are
// absent, so a model cannot answer about a picture it never received (the F182
// lesson — silence is the defect).
func TestF183NoticeIsExplicit(t *testing.T) {
	notice := omittedImageNotice(6<<20, 3, 16<<20)
	for _, want := range []string{"image not sent", "16 MiB", fmt.Sprint(MaxRequestImages), "NOT"} {
		if !strings.Contains(notice, want) {
			t.Fatalf("notice %q is missing %q", notice, want)
		}
	}
}

// base64DecodedBytes must agree with real base64 decoding for the three lengths
// that have padding/partial-group edge cases, or the gate prices images wrongly.
func TestF183DecodedSizeMatchesRealDecode(t *testing.T) {
	for _, size := range []int{0, 1, 2, 3, 4, 5, 6, 7, 1023, 1024, 1 << 20} {
		s := base64.StdEncoding.EncodeToString(make([]byte, size))
		if got := base64DecodedBytes(s); got != size {
			t.Fatalf("base64DecodedBytes(%d-char b64 for %d bytes) = %d", len(s), size, got)
		}
		// URL-safe / unpadded variant, which MCP servers may emit.
		u := base64.RawURLEncoding.EncodeToString(make([]byte, size))
		if got := base64DecodedBytes(u); got != size {
			t.Fatalf("base64DecodedBytes(unpadded %d-char b64 for %d bytes) = %d", len(u), size, got)
		}
	}
}
