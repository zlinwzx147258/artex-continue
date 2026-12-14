package noaadapter

import (
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/noa"
)

// imageToolResult is the real-world shape: Read on a PNG returns a caption plus
// the pixels, and the pixels arrive nested inside the tool_result.
func imageToolResult(useID, caption, payload string) llm.Message {
	return llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{{
		Type: llm.BlockToolResult, ToolUseID: useID,
		Content: []llm.ContentBlock{
			llm.TextBlock(caption),
			llm.ImageBlock(llm.ImagePNG, payload),
		},
	}}}
}

// The projection must carry the image's cost. noa's flat model is text-only and
// the base64 is deliberately not projected, so without a carried cost an image is
// priced at its placeholder.
func TestProjectCarriesImageCost(t *testing.T) {
	payload := strings.Repeat("QUJDRA", 2000) // 9000 bytes
	msgs := []llm.Message{
		assistantWith(toolUse("t1", "Read", `{"file_path":"/shot.png"}`)),
		imageToolResult("t1", "[image /shot.png · image/png · 9000 bytes]", payload),
	}

	cores, _ := Project(msgs)
	var got int
	for _, c := range cores {
		if c.ContentType == noa.CTToolResult {
			got = c.ImageTokens
		}
	}
	if got != imageTokenCost {
		t.Fatalf("projected image cost=%d, want %d", got, imageTokenCost)
	}
}

// A user turn can carry an image block directly (pasted or attached), not only
// one returned by a tool. It has no text body at all, so it must not project away
// to a free core.
func TestProjectCarriesTopLevelImageCost(t *testing.T) {
	msgs := []llm.Message{{Role: llm.RoleUser, Content: []llm.ContentBlock{
		llm.TextBlock("what is this?"),
		llm.ImageBlock(llm.ImagePNG, "aGk="),
	}}}

	cores, _ := Project(msgs)
	total := 0
	for _, c := range cores {
		total += c.ImageTokens
	}
	if total != imageTokenCost {
		t.Fatalf("projected top-level image cost=%d, want %d", total, imageTokenCost)
	}
}

// The headline defect: the pressure ladder's estimate (lastTokenCount, via
// resolveTokenCount → estimateProjectedTokens) must rise by ~1600 for a session
// holding one image, not by the ~9 its placeholder costs.
//
// The baseline is the SAME session minus the pixels, measured on its own ladder,
// so the assertion is a delta and cannot be satisfied by unrelated drift.
func TestLadderEstimateChargesImageNotItsPlaceholder(t *testing.T) {
	const caption = "[image /shot.png · image/png · 9000 bytes]"
	build := func(withImage bool) []llm.Message {
		msgs := []llm.Message{
			userText("Look at the screenshot and describe the layout."),
			assistantWith(toolUse("t1", "Read", `{"file_path":"/shot.png"}`)),
		}
		if withImage {
			return append(msgs, imageToolResult("t1", caption, strings.Repeat("QUJDRA", 2000)))
		}
		// Text-only twin: identical caption, no pixels.
		return append(msgs, toolResult("t1", caption))
	}

	withImage := simSession(t, 200_000)
	withImage.View(build(true))
	imageLadder := ladderTokens(withImage)

	textOnly := simSession(t, 200_000)
	textOnly.View(build(false))
	textLadder := ladderTokens(textOnly)

	delta := imageLadder - textLadder
	if delta < 1500 {
		t.Fatalf("projected image added %d tokens (image=%d, text-only=%d); an image costs ~%d "+
			"and its placeholder ~%d — the ladder is sizing the placeholder, so a "+
			"screenshot-heavy session under-reports its context and compresses too late",
			delta, imageLadder, textLadder, imageTokenCost, len(caption)/4)
	}
	if delta > imageTokenCost+64 {
		t.Fatalf("projected image added %d tokens, want about %d", delta, imageTokenCost)
	}
}

// Iron rule: with no image anywhere, the projected estimate is byte-for-byte the
// value the text-only estimator produces — the ladder must not drift.
func TestProjectedEstimateTextOnlyUnchanged(t *testing.T) {
	msgs := []llm.Message{
		userText("Audit the build."),
		assistantWith(toolUse("c1", "Bash", `{"command":"go build ./..."}`)),
		toolResult("c1", strings.Repeat("y", 4000)),
		assistantWith(toolUse("c2", "Bash", `{"command":"go vet ./..."}`)),
		toolResult("c2", "clean"),
	}
	sess := simSession(t, 200_000)
	sess.View(msgs)

	cores, _ := Project(msgs)
	st := sess.State()

	// The new path must agree exactly with a plain text-only sum, because every
	// core's ImageTokens is 0.
	plain := 0
	for _, c := range cores {
		plain += noa.DefaultCountTokens(c.Text)
	}
	if got := estimateProjectedTokens(cores, st, sess.Config()); got != plain {
		t.Fatalf("projected estimate=%d, want the unchanged text-only %d", got, plain)
	}
	if got, want := estimateCoreTokens(cores), plain; got != want {
		t.Fatalf("estimateCoreTokens=%d, want %d", got, want)
	}
}

// A tool result carrying an image must still reach the provider as pixels. The
// reattach happens in Reassemble, driven by the origins recorded at projection,
// and it must keep working while the cost is carried alongside.
func TestViewStillDeliversImageBlocks(t *testing.T) {
	payload := strings.Repeat("QUJDRA", 2000)
	msgs := []llm.Message{
		userText("Look at the screenshot."),
		assistantWith(toolUse("t1", "Read", `{"file_path":"/shot.png"}`)),
		imageToolResult("t1", "[image /shot.png · image/png · 9000 bytes]", payload),
	}

	sess := simSession(t, 200_000)
	view := sess.View(msgs)

	found := 0
	for _, m := range view {
		for _, b := range m.Content {
			if b.Type == llm.BlockImage && b.Data == payload {
				found++
			}
			for _, inner := range b.Content {
				if inner.Type == llm.BlockImage && inner.Data == payload {
					found++
				}
			}
		}
	}
	if found == 0 {
		t.Fatal("the image did not reach the provider: it would be billed ~1600 tokens while " +
			"the model sees only a placeholder, and the estimate above would be fiction")
	}
}
