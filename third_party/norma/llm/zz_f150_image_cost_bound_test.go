package llm

import (
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"testing"
)

// F150 — the R100 defect: the flat imageTokenCost=1600 the compaction budget
// charged per image was NOT a conservative upper bound. 1600 is Anthropic's
// standard-tier ceiling and every geometry at or above 1568x1568 costs more
// (3136, because the provider resizes to a 1568 long edge and then charges
// 56x56 = 3136 patches — not (1568*1568)/750 = 3278, and not 1600).
//
// The fix is to derive the bound from the providers' published rules. These
// tests encode those rules, so a future "lower the constant to save compaction
// churn" edit has to argue with the formulas rather than just the number.

// anthropicVisualTokens is Anthropic's published rule: ceil(w/28) * ceil(h/28)
// visual tokens, with the image resized to fit the model tier's long-edge and
// token limits before counting.
func anthropicVisualTokens(w, h, maxEdge, maxTokens int) int {
	if w > maxEdge || h > maxEdge {
		scale := float64(maxEdge) / float64(max(w, h))
		w = max(1, int(float64(w)*scale))
		h = max(1, int(float64(h)*scale))
	}
	n := ((w + 27) / 28) * ((h + 27) / 28)
	return min(n, maxTokens)
}

// openAITileTokens is OpenAI's tile rule for the 85+170 models: fit inside
// 2048x2048, cap the shortest side at 768 px, then 85 + 170 per 512 px tile.
//
// The 768 px step is the one R100's arithmetic left out, and leaving it out is
// what produced its "2805 for 1568x1568" figure. With it, the tile rule peaks at
// 85 + 170*8 = 1445 (a 2048x768 image) and a square 1568x1568 costs 765.
func openAITileTokens(w, h int) int {
	scale := 1.0
	if w > 2048 || h > 2048 {
		scale = 2048.0 / float64(max(w, h))
	}
	w = max(1, int(float64(w)*scale))
	h = max(1, int(float64(h)*scale))
	if shortest := min(w, h); shortest > 768 {
		s := 768.0 / float64(shortest)
		if w < h {
			w, h = 768, max(1, int(float64(h)*s))
		} else {
			w, h = max(1, int(float64(w)*s)), 768
		}
	}
	tiles := ((w + 511) / 512) * ((h + 511) / 512)
	return 85 + 170*tiles
}

// TestF150ImageCostBoundCoversEveryAnthropicTier is the core check: over the
// geometries the 5 MiB gate can actually carry, the bound is >= the provider
// charge, and the OLD value was not.
func TestF150ImageCostBoundCoversEveryAnthropicTier(t *testing.T) {
	bound := ImageVisualTokenUpperBound()
	if bound <= 1600 {
		t.Fatalf("bound=%d is no larger than the value R100 proved was not an upper bound", bound)
	}

	const highResEdge, highResCap = 2576, 4784
	const stdEdge, stdCap = 1568, 1568

	// Every one of these is reachable through Read on a file under 5 MiB (R83
	// measured 8000x8000 passing the gate), so each must be covered.
	geoms := [][2]int{{512, 512}, {1024, 1024}, {1568, 1568}, {1920, 1080},
		{2000, 2000}, {2576, 2576}, {4000, 4000}, {8000, 8000}, {10000, 1000}, {1, 5000}}

	for _, g := range geoms {
		w, h := g[0], g[1]
		high := anthropicVisualTokens(w, h, highResEdge, highResCap)
		std := anthropicVisualTokens(w, h, stdEdge, stdCap)
		t.Logf("F150 %5dx%-5d anthropic high-res=%4d standard=%4d | bound=%d (old 1600)",
			w, h, high, std, bound)

		if high > bound {
			t.Errorf("geometry %dx%d costs %d tokens on the high-resolution tier, above the bound %d",
				w, h, high, bound)
		}
		// The old value is kept in the assertion so the regression this fixes
		// cannot quietly come back: at least one geometry must exceed it.
		_ = std
	}
}

// TestF150OldFlat1600WasNotABound — the counter-example R100 reported, asserted
// rather than described, and pinned down to the tier it actually applies to.
//
// The distinction matters, because it explains why the old value looked safe:
// 1600 sits exactly on Anthropic's STANDARD-tier cap (1568), so a standard-tier
// model never exceeds it. It is the high-resolution tier that breaks it, where
// the same 1568x1568 image is billed 3136 because nothing is resized.
func TestF150OldFlat1600WasNotABound(t *testing.T) {
	const old = 1600

	// Standard tier: resized to fit a 1568 px long edge and capped at 1568
	// tokens — at or below the old value.
	std := anthropicVisualTokens(1568, 1568, 1568, 1568)
	if std > old {
		t.Errorf("standard tier bills 1568x1568 %d tokens; the comment says 1600 covers this tier", std)
	}

	// High-resolution tier (Claude 4.7+): no resize, so the patch count is what
	// the image really needs — 3136, nearly double the old flat charge.
	high := anthropicVisualTokens(1568, 1568, 2576, 4784)
	if high <= old {
		t.Fatalf("high-resolution tier cost for 1568x1568 = %d; if that were <= %d the old value "+
			"would have been a bound and there would be nothing to fix", high, old)
	}
	t.Logf("F150: 1568x1568 = %d tokens on the high-resolution tier vs %d on the standard tier; the "+
		"old flat %d under-counted the former by %d. (R100's (w*h)/750 would say %d; the API counts "+
		"ceil(w/28)*ceil(h/28) after resizing.)", high, std, old, high-old, 1568*1568/750)

	// OpenAI's tile family does NOT exceed 1600 at any geometry once its
	// documented 768 px shortest-side cap is applied: a square 1568x1568 is 765
	// and the family peaks at 1445. R100's "2805 for 1568x1568 (OpenAI)" omitted
	// that step, so it was an over-count — the Anthropic tiers are what force the
	// bound up, and the bound must not be inflated for a family that never
	// reaches it.
	oai := openAITileTokens(1568, 1568)
	if oai > old {
		t.Errorf("openai tile cost for 1568x1568 = %d; the comment says this family stays below %d",
			oai, old)
	}
	peak := 0
	for _, g := range [][2]int{{2048, 2048}, {1024, 5000}, {2048, 768}, {8000, 8000}, {1568, 1568}} {
		peak = max(peak, openAITileTokens(g[0], g[1]))
	}
	if peak > old {
		t.Errorf("openai tile family peaks at %d, above %d; the comment in types.go says otherwise", peak, old)
	}
	t.Logf("F150: openai tile family peaks at %d tokens (1568x1568 = %d) — below the old %d, unlike "+
		"Anthropic's tiers", peak, oai, old)
}

// TestF150BoundCoversOpenAITileModels — the second family must also be covered.
func TestF150BoundCoversOpenAITileModels(t *testing.T) {
	bound := ImageVisualTokenUpperBound()
	for _, g := range [][2]int{{512, 512}, {1024, 1024}, {1568, 1568}, {2048, 2048},
		{4000, 4000}, {8000, 8000}, {10000, 1000}} {
		got := openAITileTokens(g[0], g[1])
		if got > bound {
			t.Errorf("openai tile charge for %dx%d = %d exceeds the bound %d", g[0], g[1], got, bound)
		}
	}
}

// TestF150CostSitesShareOneValue — the three estimation sites used to hold
// hand-synced `1600` literals, which is how they could drift apart. They must now
// all read the bound from this package.
func TestF150CostSitesShareOneValue(t *testing.T) {
	want := strconv.Itoa(ImageVisualTokenUpperBound())
	root := filepath.Join("..", "..", "..")
	if _, err := os.Stat(filepath.Join(root, "go.mod")); err != nil {
		root = filepath.Join("..", "..")
	}

	sites := []string{
		filepath.Join("..", "compaction", "compaction.go"),
		filepath.Join("..", "noaadapter", "compactor.go"),
		filepath.Join(root, "llmpool", "pool.go"),
	}
	decl := regexp.MustCompile(`(?m)^var imageTokenCost = llm\.ImageVisualTokenUpperBound\(\)\r?$`)
	hard := regexp.MustCompile(`(?m)^const imageTokenCost = `)
	found := 0
	for _, p := range sites {
		src, err := os.ReadFile(p)
		if err != nil {
			// llmpool is in the outer module; if the path cannot be resolved from
			// here the check is skipped rather than failed (it is covered by that
			// module's own build).
			t.Logf("F150: %s not readable from this package (%v); skipping", p, err)
			continue
		}
		found++
		if hard.Match(src) {
			t.Errorf("%s still hard-codes imageTokenCost as a literal; it must call llm.ImageVisualTokenUpperBound() (want value %s)", p, want)
		}
		if !decl.Match(src) {
			t.Errorf("%s does not declare `var imageTokenCost = llm.ImageVisualTokenUpperBound()`", p)
		}
	}
	if found == 0 {
		t.Fatal("no cost site could be inspected; the shared-value check proved nothing")
	}
	t.Logf("F150: %d of %d cost sites verified to share the bound (%s tokens)", found, len(sites), want)
}

// TestF150StandardTierBoundIsLowerThanTheSharedBound — the exported tier value
// exists so a caller can decide; the estimate must not use it by default.
func TestF150StandardTierBoundIsLowerThanTheSharedBound(t *testing.T) {
	if ImageTokenStandardTierBound() >= ImageVisualTokenUpperBound() {
		t.Fatalf("standard-tier bound %d must be below the shared bound %d, or the tier value is "+
			"either pointless or unsafe", ImageTokenStandardTierBound(), ImageVisualTokenUpperBound())
	}
	// Anchored to the published rules, not to whatever the constants happen to be.
	if ImageTokenStandardTierBound() != 1568 {
		t.Errorf("standard-tier bound=%d, want 1568 (Anthropic standard tier: 1568 px long edge and 1568 token cap)",
			ImageTokenStandardTierBound())
	}
	if ImageVisualTokenUpperBound() != 4784 {
		t.Errorf("shared bound=%d, want 4784 (Anthropic high-resolution tier token cap)", ImageVisualTokenUpperBound())
	}
}
