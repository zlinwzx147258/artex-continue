package sidequestion

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// AX-06: compactSnapshot must strip raw BlockImage.Data (including nested
// images inside BlockToolResult.Content) on a deep copy of base[:start] before
// json.Marshal so multi-MB screenshots do not exhaust the 12-call summarize cap
// or mutate base[start:] / the live Snapshot.
func TestF402AX06CompactSnapshotStripsPrefixImagesWithoutMutatingSuffixOrSnapshot(t *testing.T) {
	// Two 1.4 MiB base64 image payloads (~2.8 MiB total), well above the
	// 12 * 96 KB (~1.15 MB) summarize ceiling if marshaled verbatim.
	prefixUserImg := strings.Repeat("A", 1400000)
	prefixToolImg := strings.Repeat("B", 1400000)
	suffixRetainedImg := "RETAINED_SUFFIX_IMAGE_BASE64_DATA"

	req := llm.CompletionRequest{
		System:    []string{"system"},
		MaxTokens: 128,
		Messages: []llm.Message{
			// Prefix group 1: user message with large raw image + text.
			{
				Role: llm.RoleUser,
				Content: []llm.ContentBlock{
					llm.TextBlock(strings.Repeat("early context evidence ", 5000)),
					llm.ImageBlock(llm.ImagePNG, prefixUserImg),
				},
			},
			// Prefix group 2: tool_use + tool_result containing nested BlockImage.
			{
				Role: llm.RoleAssistant,
				Content: []llm.ContentBlock{
					{Type: llm.BlockToolUse, ID: "img-tool-1", Name: "Read", Input: json.RawMessage(`{"path":"shot.png"}`)},
				},
			},
			{
				Role: llm.RoleUser,
				Content: []llm.ContentBlock{
					llm.ToolResultBlocks("img-tool-1", []llm.ContentBlock{
						llm.TextBlock("screenshot captured"),
						llm.ImageBlock(llm.ImageJPEG, prefixToolImg),
					}, false),
				},
			},
			// Retained suffix group: recent user message with an image that must stay intact.
			{
				Role: llm.RoleUser,
				Content: []llm.ContentBlock{
					llm.TextBlock("latest finding screenshot"),
					llm.ImageBlock(llm.ImageWebP, suffixRetainedImg),
				},
			},
		},
	}

	snap := Snapshot{Request: req, Model: Model{WindowTokens: 32000}}
	beforeSnapJSON := string(mustJSON(t, snap))

	summaryCalls := 0
	var summaryInputs []string
	var finalReq llm.CompletionRequest
	p := fakeProvider{complete: func(_ context.Context, r llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
		if r.Thinking == "disabled" {
			summaryCalls++
			summaryInputs = append(summaryInputs, r.Messages[0].Text())
			return assistant("compacted summary with screenshots noted"), "end_turn", llm.Usage{OutputTokens: 10}, nil
		}
		finalReq = r
		return assistant("answered cleanly"), "end_turn", llm.Usage{OutputTokens: 5}, nil
	}}

	var memory Memory
	out, info, err := (SideQuestionService{p}).Respond(t.Context(), snap, "what is on screen?", replayFixture(nil, &memory), ContextOptions{}, nil)
	if err != nil {
		t.Fatalf("AX-06 regression: Respond failed on snapshot with large prefix images: %v", err)
	}
	if !info.SnapshotSummarized {
		t.Fatal("expected snapshot compaction to run")
	}
	if out.Text != "answered cleanly" {
		t.Fatalf("unexpected answer: %+v", out)
	}
	if summaryCalls == 0 || summaryCalls > 3 {
		t.Fatalf("expected compact summary in <=3 calls after stripping 2.8 MB of base64, got %d calls", summaryCalls)
	}

	joinedSummary := strings.Join(summaryInputs, "\n")
	if strings.Contains(joinedSummary, strings.Repeat("A", 128)) || strings.Contains(joinedSummary, strings.Repeat("B", 128)) {
		t.Fatal("raw base64 image data leaked into summarizer input")
	}
	if !strings.Contains(joinedSummary, "[omitted image: image/png") || !strings.Contains(joinedSummary, "[omitted image: image/jpeg") {
		t.Fatalf("expected omitted-image placeholders in summarizer input, got snippet: %.400s", joinedSummary)
	}

	// Retained suffix image MUST remain intact in the answering request.
	finalJSON := string(mustJSON(t, finalReq))
	if !strings.Contains(finalJSON, suffixRetainedImg) {
		t.Fatal("retained suffix image was stripped or lost from the answering request")
	}

	// Live Snapshot must NEVER be mutated.
	if afterSnapJSON := string(mustJSON(t, snap)); afterSnapJSON != beforeSnapJSON {
		t.Fatal("live snapshot.Request was mutated during compactSnapshot")
	}
}
