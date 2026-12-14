package compaction

import (
	"context"
	"strconv"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// imageReadPair builds one RoundTrip shaped exactly like the Read tool's image
// result (third_party/norma/tool/files.go readImageResult): an assistant Read
// tool_use and a user tool_result whose content is [caption text, image block].
func imageReadPair(id, path string) []llm.Message {
	caption := "[image " + path + " · image/png · 138 bytes · 64x64]"
	return []llm.Message{
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockToolUse, ID: id, Name: "Read", Input: []byte(`{"file_path":"` + path + `"}`)},
		}},
		{Role: llm.RoleUser, Content: []llm.ContentBlock{
			llm.ToolResultBlocks(id, []llm.ContentBlock{
				llm.TextBlock(caption),
				llm.ImageBlock(llm.ImagePNG, "iVBORw0KGgoAAAANSUhEUgAAAEAAAABAAQMAAACQp+OdAAAAA1BMVEX///+nxBvIAAAAEUlEQVR4nGP4z8DAwMDAxAQAEgAB/5b2jQAAAABJRU5ErkJggg=="),
			}, false),
		}},
	}
}

func manyImageReadPairs(n int) []llm.Message {
	var msgs []llm.Message
	for i := range n {
		msgs = append(msgs, imageReadPair("r"+strconv.Itoa(i), "uploads/shot"+strconv.Itoa(i)+".png")...)
	}
	return msgs
}

// countImages counts every image block the request would carry, including one
// nested inside a tool_result (the Read shape).
func countImages(msgs []llm.Message) int {
	n := 0
	for _, m := range msgs {
		for _, b := range m.Content {
			n += imagesIn(b)
		}
	}
	return n
}

func imagesIn(b llm.ContentBlock) int {
	switch b.Type {
	case llm.BlockImage:
		return 1
	case llm.BlockToolResult:
		n := 0
		for _, cb := range b.Content {
			n += imagesIn(cb)
		}
		return n
	}
	return 0
}

// stripImages returns a copy of msgs with every image block removed, so the
// estimate's image charge can be isolated by differencing (no mirroring of
// blockChars' internals).
func stripImages(msgs []llm.Message) []llm.Message {
	out := make([]llm.Message, 0, len(msgs))
	for _, m := range msgs {
		nc := make([]llm.ContentBlock, 0, len(m.Content))
		for _, b := range m.Content {
			if b.Type == llm.BlockImage {
				continue
			}
			if b.Type == llm.BlockToolResult {
				b.Content = stripImageBlocks(b.Content)
			}
			nc = append(nc, b)
		}
		out = append(out, llm.Message{Role: m.Role, Content: nc})
	}
	return out
}

func stripImageBlocks(bs []llm.ContentBlock) []llm.ContentBlock {
	out := make([]llm.ContentBlock, 0, len(bs))
	for _, b := range bs {
		if b.Type == llm.BlockImage {
			continue
		}
		if b.Type == llm.BlockToolResult {
			b.Content = stripImageBlocks(b.Content)
		}
		out = append(out, b)
	}
	return out
}

// imageTokensCharged derives, from the estimate itself, how many tokens of the
// view are image charge: estimate(with images) − estimate(same view, images
// stripped), in tokens.
func imageTokensCharged(msgs []llm.Message) int {
	chars := 0
	for _, m := range msgs {
		for _, b := range m.Content {
			chars += blockChars(b)
		}
	}
	noImg := 0
	for _, m := range stripImages(msgs) {
		for _, b := range m.Content {
			noImg += blockChars(b)
		}
	}
	return (chars - noImg) / 4
}

// TestMicroCompactImageIdempotent — MicroCompact runs on every turn, so the
// cleared-with-pixels form must be recognised as already done. If it were not, each
// turn would report a change that reclaimed nothing (and a test that only checked
// `changed` would call that a pass).
func TestMicroCompactImageIdempotent(t *testing.T) {
	c := New(Config{ContextWindow: 40000, MaxOutputTokens: 8000}, nil)
	msgs := manyImageReadPairs(12)
	out1, changed1 := c.microCompact(msgs)
	if !changed1 {
		t.Fatal("first pass should change")
	}
	out2, changed2 := c.microCompact(out1)
	if changed2 {
		t.Fatal("second pass must be a no-op (images already in cleared form)")
	}
	if countImages(out1) != countImages(out2) {
		t.Fatalf("idempotence violated: %d then %d images", countImages(out1), countImages(out2))
	}
}

// TestMicroCompactKeepsAllImagesOfOneResult — one Read returns exactly one image
// today, but a result carrying several (or text alongside them) must not be
// half-dropped: the whole point is that no pixel disappears while the user believes
// the picture was delivered. The text half must still be shed.
func TestMicroCompactKeepsAllImagesOfOneResult(t *testing.T) {
	c := New(Config{ContextWindow: 40000, MaxOutputTokens: 8000}, nil)
	multi := llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
		llm.ToolResultBlocks("r0", []llm.ContentBlock{
			llm.TextBlock("[image a · png · 1 bytes]"),
			llm.ImageBlock(llm.ImagePNG, "AAA"),
			llm.ImageBlock(llm.ImagePNG, "BBB"),
			llm.TextBlock(strings.Repeat("noise", 100)),
		}, false),
	}}
	msgs := []llm.Message{
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockToolUse, ID: "r0", Name: "Read"}}},
		multi,
	}
	msgs = append(msgs, manyImageReadPairs(microKeepRecent)...) // push r0 out of the keep window

	out, changed := c.microCompact(msgs)
	if !changed {
		t.Fatal("expected a change")
	}
	var images, texts int
	for _, b := range out[1].Content {
		if b.Type != llm.BlockToolResult {
			continue
		}
		for _, cb := range b.Content {
			switch cb.Type {
			case llm.BlockImage:
				images++
			case llm.BlockText:
				texts++
			}
		}
		if !strings.Contains(out[1].Content[0].Content[0].Text, microClearedMessage) {
			t.Fatalf("cleared marker missing: %+v", out[1].Content[0].Content)
		}
	}
	if images != 2 {
		t.Fatalf("kept %d of 2 images — a partial drop is the silent failure this guards", images)
	}
	if texts != 1 {
		t.Fatalf("text half not shed: %d text blocks kept, want 1 (the marker)", texts)
	}
}

// TestMicroCompactSkipsNonImageCompactableResults — the plain-text path must be
// byte-for-byte what it was before the fix (marker only, no image handling).
func TestMicroCompactSkipsNonImageCompactableResults(t *testing.T) {
	c := New(Config{ContextWindow: 40000, MaxOutputTokens: 8000}, nil)
	msgs := manyReadPairs(microKeepRecent + 3)
	out, changed := c.microCompact(msgs)
	if !changed {
		t.Fatal("expected a change")
	}
	for _, m := range out {
		for _, b := range m.Content {
			if b.Type != llm.BlockToolResult {
				continue
			}
			if strings.Contains(resultText(b), "cleared") && !isCleared(b.Content) {
				t.Fatalf("cleared text result should be exactly the marker, got %+v", b.Content)
			}
		}
	}
}

// TestClearedBodyKeepsImageOrder — the marker goes first and the images keep their
// original order, so a multi-image result is not silently reshuffled.
func TestClearedBodyKeepsImageOrder(t *testing.T) {
	got, ok := clearedBody([]llm.ContentBlock{
		llm.TextBlock("caption"),
		llm.ImageBlock(llm.ImagePNG, "FIRST"),
		llm.TextBlock("mid"),
		llm.ImageBlock(llm.ImageJPEG, "SECOND"),
	})
	if !ok {
		t.Fatal("expected a change")
	}
	if len(got) != 3 {
		t.Fatalf("want marker + 2 images, got %d blocks", len(got))
	}
	if got[0].Text != microClearedMessage || got[1].Data != "FIRST" || got[2].Data != "SECOND" {
		t.Fatalf("order/content wrong: %+v", got)
	}
	// Already-cleared forms must report no change in either shape.
	if _, ok := clearedBody([]llm.ContentBlock{llm.TextBlock(microClearedMessage)}); ok {
		t.Fatal("plain cleared marker should be a no-op")
	}
	if _, ok := clearedBody(got); ok {
		t.Fatal("cleared-with-images should be a no-op")
	}
}

// so MicroCompact replaced the whole tool_result (pixels included) with
// "[Old tool result content cleared]". Measured 12 images in, 5 out
// (microKeepRecent). The user asked the model to look at 12 pictures and the model
// silently received 5.
func TestMicroCompactKeepsImagesInRequest(t *testing.T) {
	c := New(Config{ContextWindow: 40000, MaxOutputTokens: 8000}, nil)
	const n = 12
	msgs := manyImageReadPairs(n)
	view := llm.MessagesForAPI(c.Pre(context.Background(), msgs, 0))
	if got := countImages(view); got != n {
		t.Fatalf("request carries %d of %d images after compaction — pixels were silently dropped", got, n)
	}
}

// TestMicroCompactImageChargeMatchesRequest — the billing口径 must agree with the
// request: exactly one imageTokenCost of charge per image actually carried, and
// zero charge for an image that was dropped. Runs in both directions so neither
// "charged but not sent" (R65's finding) nor "sent but not charged" can pass.
func TestMicroCompactImageChargeMatchesRequest(t *testing.T) {
	c := New(Config{ContextWindow: 40000, MaxOutputTokens: 8000}, nil)
	const n = 12
	view := llm.MessagesForAPI(c.Pre(context.Background(), manyImageReadPairs(n), 0))

	carried := countImages(view)
	charged := imageTokensCharged(view) / imageTokenCost
	if charged != carried {
		t.Fatalf("charge/request mismatch: %d images carried but %d charged (imageTokenCost=%d)", carried, charged, imageTokenCost)
	}
	if carried != n {
		t.Fatalf("expected all %d images carried, got %d", n, carried)
	}

	// Negative control: drop the images without touching the accounting and the
	// consistency check must notice (this is the direction option (b) must honor).
	stripped := stripImages(view)
	if got := imageTokensCharged(stripped); got != 0 {
		t.Fatalf("control: stripped view still charged %d image tokens", got)
	}
}

// TestMicroCompactStillClearsText guards the fix does not disable compaction: the
// brief of MicroCompact is to shed the bulky text of stale results, only the
// pixels are exempt.
func TestMicroCompactStillClearsText(t *testing.T) {
	c := New(Config{ContextWindow: 40000, MaxOutputTokens: 8000}, nil)
	// Mixed: text-only reads plus image reads, so both paths run in one pass.
	msgs := manyReadPairs(microKeepRecent + 4)
	msgs = append(msgs, manyImageReadPairs(microKeepRecent+4)...)
	view := llm.MessagesForAPI(c.Pre(context.Background(), msgs, 0))

	if got := countImages(view); got != microKeepRecent+4 {
		t.Fatalf("image reads lost pixels: %d images carried, want %d", got, microKeepRecent+4)
	}
	cleared := 0
	for _, m := range view {
		for _, b := range m.Content {
			if b.Type == llm.BlockToolResult && strings.HasPrefix(resultText(b), microClearedMessage) {
				cleared++
			}
		}
	}
	if cleared == 0 {
		t.Fatal("no stale result body was cleared — compaction stopped reclaiming context")
	}
}
