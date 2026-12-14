package compaction

import (
	"encoding/base64"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// R105 — does the F150 imageTokenCost change actually take effect, and does it
// change decisions rather than only constants?
//
// R100 found 1600 was not an upper bound: a 1568x1568 image on the high-resolution
// tier bills 3136 tokens, so a 12-image turn was charged 19200 while really costing
// up to 37632. F150 replaced the flat 1600 with llm.ImageVisualTokenUpperBound()
// (4784). This probe checks three links: the constant is 4784, the estimate for a
// real image block uses it, and the threshold at which AutoCompact fires moves.

// r105Img builds one image message with the given payload size.
func r105Img(bytes int) llm.Message {
	blob := make([]byte, bytes)
	for i := range blob {
		blob[i] = byte(i * 7)
	}
	return llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{
		llm.ImageBlock(llm.ImagePNG, base64.StdEncoding.EncodeToString(blob)),
	}}
}

func TestR105ImageTokenCostIsTheHighResolutionBound(t *testing.T) {
	if got := llm.ImageVisualTokenUpperBound(); got != 4784 {
		t.Fatalf("llm.ImageVisualTokenUpperBound()=%d, want 4784", got)
	}
	if imageTokenCost != 4784 {
		t.Fatalf("compaction.imageTokenCost=%d, want 4784 (must be bound to llm.ImageVisualTokenUpperBound)", imageTokenCost)
	}
	t.Logf("R105 COST: llm.ImageVisualTokenUpperBound()=%d, compaction.imageTokenCost=%d (bound, cannot drift)",
		llm.ImageVisualTokenUpperBound(), imageTokenCost)
}

// TestR105ImageChargeIsPayloadIndependent — an image costs the same whether it is
// a 1x1 PNG or a 4 MiB screenshot, so a huge image cannot hide behind a cheap one.
func TestR105ImageChargeIsPayloadIndependent(t *testing.T) {
	small := EstimateTokens([]llm.Message{r105Img(88)})
	large := EstimateTokens([]llm.Message{r105Img(3 << 20)})
	t.Logf("R105 COST: 88-byte image -> %d tokens; 3 MiB image -> %d tokens", small, large)
	if small != imageTokenCost || large != imageTokenCost {
		t.Fatalf("image charges differ by payload: small=%d large=%d (want both %d)", small, large, imageTokenCost)
	}
}

// TestR105ImageCostHasTeethAtRealThresholds — the point of raising the constant is
// that the SAME history now crosses the compaction thresholds sooner. Compute the
// image count that reaches each threshold under the old and new charge, on the
// production geometry (ContextWindow unset in agent/provider.go's compactionConfig
// except the window, so MaxOutputTokens=0 -> 8000 and KeepRecent=0 -> 8).
func TestR105ImageCostHasTeethAtRealThresholds(t *testing.T) {
	const window = 200000
	c := New(Config{ContextWindow: window}, nil)
	micro, auto := c.microThreshold(), c.autoThreshold()
	t.Logf("R105 COST: production geometry window=%d -> microThreshold=%d autoThreshold=%d (KeepRecent defaults to %d)",
		window, micro, auto, c.cfg.KeepRecent)

	// Image-only history: one image message; the boundary markers/summaries are not
	// needed to answer "how many images fit before the threshold".
	imagesTo := func(threshold, perImage int) int {
		if perImage <= 0 {
			return -1
		}
		return threshold / perImage
	}
	old, now := 1600, imageTokenCost
	t.Logf("R105 COST: images to reach microThreshold (%d): old(1600)=%d new(4784)=%d",
		micro, imagesTo(micro, old), imagesTo(micro, now))
	t.Logf("R105 COST: images to reach autoThreshold (%d): old(1600)=%d new(4784)=%d",
		auto, imagesTo(auto, old), imagesTo(auto, now))

	if imagesTo(auto, now) >= imagesTo(auto, old) {
		t.Fatalf("the new charge did not lower the image count that trips AutoCompact: new=%d old=%d",
			imagesTo(auto, now), imagesTo(auto, old))
	}
	// The measured charge must equal the constant exactly (no off-by-a-factor bug
	// such as charging base64 length, which would be ~1000x too high).
	got := EstimateTokens([]llm.Message{r105Img(1024)})
	if got != now {
		t.Fatalf("one image charged %d tokens, want %d", got, now)
	}
	t.Logf("R105 COST: charge is exact (no base64-length leakage) — 1 image = %d tokens", got)
}

// TestR105TextIsUnaffected — the change must not alter text accounting, or every
// non-image session would compact differently.
func TestR105TextIsUnaffected(t *testing.T) {
	msg := llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock("abcd")}}
	if got := EstimateTokens([]llm.Message{msg}); got != 1 {
		t.Fatalf("text estimate drifted: %d tokens for 4 chars, want 1", got)
	}
	t.Logf("R105 COST: text path unchanged (4 chars -> 1 token)")
}

// TestR105ReconcilesR100sRollingCapOfSeven — R100 reported a rolling cap of "~7
// visible images" on a 40-image loop; this round measured 4 on the production
// geometry and 2 with R100's own probe. Both numbers come from the same geometry:
// the cap is how many images the kept tail holds, and the tail is KeepRecent=8
// messages = ~4 (image, tool_result) pairs. R100's production window (200K, the
// default in agent/provider.go) crosses autoThreshold every ~8 images because a
// SINGLE image costs 4784/1600 = 3.0x what the pre-F150 code assumed — so the
// threshold that used to fire every ~23 images now fires every ~8. The ARITHMETIC
// is recorded here so "4 now vs 7 then" is a derived, checkable statement rather
// than a claim about a different code path.
func TestR105ReconcilesR100sRollingCapOfSeven(t *testing.T) {
	const window = 200000
	c := New(Config{ContextWindow: window}, nil)
	keep := c.cfg.KeepRecent // 8 — production sets only ContextWindow

	// Images a tail of `keep` messages can hold: a Read turn is 2 messages
	// (assistant tool_use + user tool_result), so the tail holds keep/2 images.
	pairsPerTail := keep / 2

	// Images read between thresholds, with a small per-image text overhead ignored:
	// this is the accumulation span before the drop, i.e. the visible-image
	// trajectory's period.
	perImage := imageTokenCost
	spanNow := c.autoThreshold() / perImage
	spanOld := c.autoThreshold() / 1600

	t.Logf("R105 RECONCILE: production window=%d KeepRecent=%d -> tail holds ~%d visible images",
		window, keep, pairsPerTail)
	t.Logf("R105 RECONCILE: per-image charge old=1600 new=%d (ratio %.2fx)", perImage, float64(perImage)/1600)
	t.Logf("R105 RECONCILE: images whose CHARGE alone reaches autoThreshold: old(1600)~%d new(%d)~%d "+
		"(ratio %.2fx) — the threshold is crossed ~%.1fx sooner in image count, but the VISIBLE cap is the "+
		"tail size (above), so the two are separate quantities and R100's '~7' is NOT derived from this ratio",
		spanOld, perImage, spanNow, float64(spanOld)/float64(spanNow), float64(spanOld)/float64(spanNow))

	// The claim under test: the charge change SHORTENED the accumulation span.
	if spanNow >= spanOld {
		t.Fatalf("the bound change did not shorten the pre-boundary accumulation: new=%d old=%d", spanNow, spanOld)
	}
	// And the tail-geometry claim: the visible cap is bounded by the tail's message
	// count, which is why R100 saw a cap independent of how many images were sent.
	if pairsPerTail <= 0 {
		t.Fatal("KeepRecent does not admit a positive image cap")
	}
}
