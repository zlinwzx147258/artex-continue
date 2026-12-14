package noa

import (
	"strings"
	"testing"
)

// M4 defect 2: a projected image block carries no text to measure (its base64 is
// deliberately not projected), so pricing a core by Text alone charged it the
// length of its placeholder — single-digit tokens against a real cost of ~1600.
// CoreTokens must add the carried cost.
func TestCoreTokensAddsImageTokens(t *testing.T) {
	m := CoreMessage{Role: RoleTool, ContentType: CTToolResult, Text: "abcdefgh", ImageTokens: 1600}
	if got, want := CoreTokens(m, nil), DefaultCountTokens("abcdefgh")+1600; got != want {
		t.Fatalf("CoreTokens(with image)=%d, want %d (text + carried image cost)", got, want)
	}

	// The carried cost is independent of the placeholder's length: an image is
	// charged the same whether it renders as 30 characters or 300.
	short := CoreMessage{ContentType: CTText, Text: "[image png]"}
	long := CoreMessage{ContentType: CTText, Text: strings.Repeat("[image png] ", 40)}
	if a, b := CoreTokens(short, nil), CoreTokens(long, nil); b-a != DefaultCountTokens(long.Text)-DefaultCountTokens(short.Text) {
		t.Fatalf("image cost scaled with the placeholder: short=%d long=%d", a, b)
	}
}

// Iron rule: a core carrying no image is priced exactly as it was before the
// field existed, for every text shape including empty and CJK.
func TestCoreTokensTextOnlyUnchanged(t *testing.T) {
	for _, s := range []string{"", "a", strings.Repeat("x", 400), "中文内容 mixed with ascii"} {
		m := CoreMessage{Role: RoleUser, ContentType: CTText, Text: s}
		if got, want := CoreTokens(m, nil), DefaultCountTokens(s); got != want {
			t.Fatalf("CoreTokens(%q)=%d, want the unchanged text estimate %d", s, got, want)
		}
	}
}

// An injected tokenizer still sizes the text; the carried image cost is added on
// top rather than being replaced by it.
func TestCoreTokensWithInjectedCounter(t *testing.T) {
	double := func(s string) int { return 2 * len(s) }
	m := CoreMessage{ContentType: CTText, Text: "abcd", ImageTokens: 1600}
	if got, want := CoreTokens(m, double), 8+1600; got != want {
		t.Fatalf("CoreTokens with an injected counter=%d, want %d", got, want)
	}
}

// ProjectedTokenCount is the pressure ladder's input; the image cost must survive
// the sizing pipeline, and a text-only view must come out byte-for-byte as before.
func TestProjectedTokenCountChargesImage(t *testing.T) {
	state := CreateInitialState("s", "/tmp/x")
	cfg := DefaultConfig(200_000)

	textOnly := []CoreMessage{{ID: "h1", Role: RoleTool, ContentType: CTToolResult, Text: "abcdefgh"}}
	withImage := append([]CoreMessage(nil), textOnly...)
	withImage[0].ImageTokens = 1600

	base := ProjectedTokenCount(textOnly, state, cfg, nil)
	got := ProjectedTokenCount(withImage, state, cfg, nil)

	if want := base + 1600; got != want {
		t.Fatalf("ProjectedTokenCount with an image=%d, want %d (text-only %d + 1600)", got, want, base)
	}
	if legacy := DefaultCountTokens("abcdefgh"); base != legacy {
		t.Fatalf("text-only projection=%d, want the unchanged %d", base, legacy)
	}
}
