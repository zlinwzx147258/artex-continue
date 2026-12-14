package noa

import (
	"strings"
	"testing"
)

// F89: CoreTokens' doc says every caller that sums a message list must use it,
// because an image core's Text is empty (or a placeholder) and its whole cost
// lives in ImageTokens. These tests pin the call sites that used to price such a
// core at count(m.Text) — i.e. at zero.
//
// The contract for each site is "an image core is not free": either it is
// charged its ImageTokens, or (truncate) it is excluded because that path
// rewrites Text and cannot reclaim image cost.

func imageCore(id string, tokens int) CoreMessage {
	// ToolName is deliberately NOT one of NeverPreserveRecentTools (Read, Bash,
	// …): those are excluded from the recency window entirely, which would make
	// the budget test below pass for the wrong reason.
	return CoreMessage{
		ID: id, Role: RoleTool, ContentType: CTToolResult,
		ToolCallID: "c" + id, ToolName: "Shot", ImageTokens: tokens,
	}
}

// CountMessageTokens is the shared per-message helper behind compress and
// recommend; it must include the carried image cost.
func TestF89CountMessageTokensChargesImage(t *testing.T) {
	m := imageCore("m1", 1600)
	if got := CountMessageTokens(m, nil); got < 1600 {
		t.Fatalf("CountMessageTokens(image core)=%d, want >= 1600 (image cost must not be priced at 0)", got)
	}
	// Text-only cores stay byte-for-byte unchanged.
	plain := CoreMessage{ID: "m2", ContentType: CTToolResult, Text: "abcdefgh"}
	if got, want := CountMessageTokens(plain, nil), DefaultCountTokens("abcdefgh"); got != want {
		t.Fatalf("CountMessageTokens(text-only)=%d, want the unchanged %d", got, want)
	}
}

// The context breakdown is the model's "where did my tokens go" view. An image
// core bucketed at 0 makes a large screenshot invisible in it.
func TestF89ContextBreakdownChargesImage(t *testing.T) {
	msgs := []CoreMessage{
		{Role: RoleUser, ContentType: CTText, Text: strings.Repeat("a", 400)},
		imageCore("img1", 1600),
	}
	bd := ComputeContextBreakdown(msgs, nil)
	if bd["tool"] < 1600 {
		t.Fatalf("breakdown[tool]=%d, want >= 1600 (image cost must land in the tool bucket)", bd["tool"])
	}
}

// ComputeProtectedRefs' token budget (PreserveRecentTokens) is a TOKEN budget.
// Pricing an image core at zero let the budget reach much further back than
// configured: the image took a recency slot without spending any of it.
func TestF89ProtectedTokenBudgetChargesImage(t *testing.T) {
	// A lone image core returning from a tool: no text at all, so text-only
	// pricing made it free. A non-NeverPreserve tool name keeps it in the window.
	var msgs []CoreMessage
	msgs = append(msgs, msg("old", RoleUser, CTText, strings.Repeat("x", 400)))
	msgs = append(msgs, imageCore("img", 3000))
	view, st := recommendFixture(t, msgs)

	cfg := DefaultConfig(200000)
	cfg.PreserveRecentMessages = 0 // isolate the token budget
	cfg.PreserveRecentTokens = 100 // far below the image's 3000-token cost

	got := computeProtectedRefs(view, st, cfg, nil)
	// The newest item is always taken before the budget check, so the image
	// itself is protected. The measurement that matters is what the budget does
	// AFTER it: with the image charged, the remaining budget is negative and the
	// older message must stay out.
	if !got[st.MessageRefs.ByRaw["img"]] {
		t.Fatal("the newest message must be protected regardless of budget")
	}
	if got[st.MessageRefs.ByRaw["old"]] {
		t.Fatal("image cost was not charged: a 3000-token image blew a 100-token budget, yet the older message was still protected")
	}
}

// TruncateLargeToolOutputs rewrites Text and reclaims only text. An image core
// has no text at all, so it can never be a candidate — and a text-bearing result
// that also carries an image must be sized on its text only, never on the image
// cost it cannot reclaim.
func TestF89TruncateDoesNotClaimImageSavings(t *testing.T) {
	msgs := []CoreMessage{
		// Image only: m.Text == "" so this is not a candidate at all.
		{ID: "t1", Role: RoleTool, ContentType: CTToolResult, ImageTokens: 4000},
	}
	// tokenCount must clear Threshold*ModelContextLimit for the valve to arm,
	// and the result must sit outside the recent-message preserve window.
	cfg := DefaultConfig(10_000)
	cfg.PreserveRecentMessages = 0
	res := TruncateLargeToolOutputs(msgs, 10_000, cfg, nil)
	if res.SavedTokens != 0 || res.TruncatedCount != 0 {
		t.Fatalf("truncated %d message(s) saving %d tokens, want 0: an image-only result has no text to reclaim",
			res.TruncatedCount, res.SavedTokens)
	}
}

// The reported saving must be the text it actually removed, never the image
// cost riding on the same core — otherwise the valve stops early believing it
// reclaimed tokens that are still in the request.
func TestF89TruncateSavingExcludesImageCost(t *testing.T) {
	big := strings.Repeat("z", 8000)
	msgs := []CoreMessage{
		// Both text and an image: still a candidate (the text is cuttable), but
		// the image cost must not be counted as saved.
		{ID: "t1", Role: RoleTool, ContentType: CTToolResult, Text: big, ImageTokens: 4000},
	}
	cfg := DefaultConfig(10_000)
	cfg.PreserveRecentMessages = 0
	res := TruncateLargeToolOutputs(msgs, 10_000, cfg, nil)
	if res.TruncatedCount != 1 {
		t.Fatalf("truncated %d message(s), want 1 (the text body is cuttable)", res.TruncatedCount)
	}
	if res.Messages[0].ImageTokens != 4000 {
		t.Fatalf("ImageTokens=%d, want 4000 preserved (the valve only edits Text)", res.Messages[0].ImageTokens)
	}
	want := DefaultCountTokens(big) - DefaultCountTokens(res.Messages[0].Text)
	if res.SavedTokens != want {
		t.Fatalf("SavedTokens=%d, want %d (removed text only, image cost excluded)", res.SavedTokens, want)
	}
	if res.SavedTokens >= 4000 {
		t.Fatalf("SavedTokens=%d, want well below the image cost: the valve must not count the image as reclaimed", res.SavedTokens)
	}
}
