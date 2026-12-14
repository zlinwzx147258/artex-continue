package tool

import (
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// FlattenForHook feeds the PostToolUse hook, whose payload is persisted to logs
// and activity records. An image block's Data is a multi-megabyte base64 string,
// so the hook must receive a short placeholder instead (M4 defect 1).
func TestFlattenForHookOmitsImageBase64(t *testing.T) {
	payload := strings.Repeat("QUJDRA", 2000) // 12000 base64 chars = 9000 decoded bytes
	res := Result{Content: []llm.ContentBlock{
		llm.TextBlock("caption"),
		llm.ImageBlock(llm.ImagePNG, payload),
	}}

	got := res.FlattenForHook()
	if strings.Contains(got, payload[:64]) {
		t.Fatal("base64 leaked into the hook payload")
	}
	if !strings.Contains(got, "image/png") || !strings.Contains(got, "9000 bytes") {
		t.Fatalf("placeholder lacks media type/size: %q", got)
	}
	if len(got) > 1024 {
		t.Fatalf("hook payload should be a short summary, got %d bytes", len(got))
	}
}

// Text-only results must stay byte-identical to Flatten so no existing hook
// consumer sees a behavioural change.
func TestFlattenForHookMatchesFlattenForTextOnly(t *testing.T) {
	res := Result{Content: []llm.ContentBlock{llm.TextBlock("a"), llm.TextBlock("b")}}

	if got, want := res.FlattenForHook(), res.Flatten(); got != want {
		t.Fatalf("text-only payload changed: %q, want %q", got, want)
	}
	if res.FlattenForHook() != "ab" {
		t.Fatalf("unexpected join: %q", res.FlattenForHook())
	}
}

// A tool result's nested blocks are described too — an image delivered inside a
// tool_result must not be invisible to the hook.
func TestFlattenForHookSeesNestedImage(t *testing.T) {
	payload := strings.Repeat("QUJDRA", 2000)
	tr := llm.ContentBlock{
		Type: llm.BlockToolResult,
		Content: []llm.ContentBlock{
			llm.TextBlock("caption"),
			llm.ImageBlock(llm.ImagePNG, payload),
		},
	}

	got := Result{Content: []llm.ContentBlock{tr}}.FlattenForHook()
	if strings.Contains(got, payload[:64]) {
		t.Fatal("nested base64 leaked into the hook payload")
	}
	if !strings.Contains(got, "9000 bytes") {
		t.Fatalf("nested image not described: %q", got)
	}
}
