package agent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

// The image placeholder must state what was there without the payload: the
// audit trail is persisted and an image's Data is base64 that can run to
// several megabytes.
func TestBlocksTextChargesImagePlaceholder(t *testing.T) {
	payload := []byte("fake png bytes")
	img := llm.ImageBlock(llm.ImagePNG, base64.StdEncoding.EncodeToString(payload))

	got := blocksText([]llm.ContentBlock{img})
	if got == "" {
		t.Fatal("image block vanished from blocksText — audit trail would show an empty result")
	}
	want := "[image image/png 14 bytes]"
	if got != want {
		t.Fatalf("blocksText(image)=%q, want %q", got, want)
	}
	if strings.Contains(got, base64.StdEncoding.EncodeToString(payload)) {
		t.Fatal("blocksText leaked the base64 payload into the audit text")
	}
}

// The caption Read emits precedes the image, so both survive in order.
func TestBlocksTextKeepsCaptionAndImage(t *testing.T) {
	img := llm.ImageBlock(llm.ImageJPEG, "aGk=") // decodes to 2 bytes
	got := blocksText([]llm.ContentBlock{llm.TextBlock("shot.png"), img})
	want := "shot.png\n[image image/jpeg 2 bytes]"
	if got != want {
		t.Fatalf("blocksText=%q, want %q", got, want)
	}
}

// A media type the caller left unset must not produce a malformed marker.
func TestBlocksTextImageWithoutMediaType(t *testing.T) {
	got := blocksText([]llm.ContentBlock{{Type: llm.BlockImage, Data: "aGk="}})
	if want := "[image image 2 bytes]"; got != want {
		t.Fatalf("blocksText=%q, want %q", got, want)
	}
}

// Regression guard for the iron rule: a text-only result is byte-identical to
// the pre-change behaviour, so no existing consumer sees new output.
func TestBlocksTextTextOnlyUnchanged(t *testing.T) {
	blocks := []llm.ContentBlock{llm.TextBlock("line one"), llm.TextBlock("line two"), llm.TextBlock("")}
	if got, want := blocksText(blocks), "line one\nline two"; got != want {
		t.Fatalf("blocksText(text-only)=%q, want %q", got, want)
	}
	// A tool result carrying nested text blocks is flattened the same way.
	nested := llm.ToolResultBlocks("t1", []llm.ContentBlock{llm.TextBlock("inner")}, false)
	if got, want := blocksText([]llm.ContentBlock{nested}), "inner"; got != want {
		t.Fatalf("blocksText(nested)=%q, want %q", got, want)
	}
}

// approvalHistory feeds the approval/audit context. An image block used to hit
// `default: continue` and leave no entry at all, so an approver reviewing an
// agent that had read a screenshot saw nothing.
func TestApprovalHistoryKeepsImageEntry(t *testing.T) {
	img := llm.ImageBlock(llm.ImagePNG, base64.StdEncoding.EncodeToString([]byte("fake png bytes")))
	msgs := []llm.Message{
		{Role: llm.RoleUser, Content: []llm.ContentBlock{llm.TextBlock("read the screenshot")}},
		{Role: llm.RoleUser, Content: []llm.ContentBlock{img}}, // tool results ride in user messages
	}

	entries, _ := approvalHistory(msgs)
	if len(entries) != 2 {
		t.Fatalf("got %d entries, want 2 — the image produced none: %+v", len(entries), entries)
	}
	if entries[1].Text != "[image image/png 14 bytes]" {
		t.Fatalf("image entry text=%q, want the placeholder", entries[1].Text)
	}
	// Thinking blocks stay withheld from audit context; that skip is deliberate.
	think, _ := approvalHistory([]llm.Message{{Role: llm.RoleAssistant, Content: []llm.ContentBlock{{Type: llm.BlockThinking, Thinking: "secret"}}}})
	if len(think) != 0 {
		t.Fatalf("thinking block reached audit context: %+v", think)
	}
}

// End-to-end: a tool returning an image (what Read does for a PNG) must reach
// the activity record's Detail with a placeholder, since that Detail is the
// activity/audit trace's copy of the tool result.
func TestCaptureRunRecordsImageToolResultPlaceholder(t *testing.T) {
	payload := base64.StdEncoding.EncodeToString([]byte("fake png bytes"))
	turn := 0
	provider := captureUsageProvider{stream: func(_ context.Context, yield func(llm.StreamEvent, error) bool) {
		turn++
		events := []llm.StreamEvent{
			{Type: llm.SETextDelta, Text: "done"},
			{Type: llm.SEMessageDelta, StopReason: "end_turn"},
		}
		if turn == 1 {
			events = []llm.StreamEvent{
				{Type: llm.SEToolUseStart, ToolID: "shot-call", ToolName: "ImageProbe"},
				{Type: llm.SEToolInputJSON, Text: `{}`},
				{Type: llm.SEMessageDelta, StopReason: "tool_use"},
			}
		}
		for _, ev := range events {
			if !yield(ev, nil) {
				return
			}
		}
	}}
	probe := tool.Build(tool.Spec{Name: "ImageProbe", Schema: map[string]any{"type": "object"},
		Run: func(context.Context, json.RawMessage, *tool.ToolContext) (tool.Result, error) {
			return tool.Result{Content: []llm.ContentBlock{
				llm.TextBlock("[image shot.png · image/png · 15 bytes]"),
				llm.ImageBlock(llm.ImagePNG, payload),
			}}, nil
		},
	})

	var activities []db.Activity
	_, _, err := captureRun(context.Background(), agentcore.Options{Provider: provider, Tools: []tool.CoreTool{probe},
		PermissionMode: permission.ModeBypass, WorkingDir: t.TempDir(), MaxTurns: 2}, "read a screenshot", func(a db.Activity) {
		activities = append(activities, a)
	})
	if err != nil {
		t.Fatal(err)
	}

	var detail string
	for _, a := range activities {
		if a.Kind == "tool_result" {
			detail = a.Detail
		}
	}
	if detail == "" {
		t.Fatalf("no tool_result activity recorded: %+v", activities)
	}
	if !strings.Contains(detail, "[image image/png 14 bytes]") {
		t.Fatalf("tool_result Detail lost the image placeholder: %q", detail)
	}
	if strings.Contains(detail, payload) {
		t.Fatalf("tool_result Detail embedded the base64 payload: %q", detail)
	}
}
