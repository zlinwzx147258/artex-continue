package noaadapter

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

// These tests lock the invariant F12 flagged as a risk: an image nested inside a
// tool_result (the shape Read returns for a screenshot) must survive noa's
// Project → Reassemble round trip all the way to the provider's wire body.
//
// The chain has three links and a break in any one of them loses the pixels:
//
//  1. noa's flat CoreMessage model is text-only, so flattenToolResult projects a
//     placeholder instead of base64; Reassemble is what puts the real image
//     blocks back (project.go rebuildBlock, BlockToolResult).
//  2. The rebuilt view replaces llm.MessagesForAPI, but it is still only a
//     []llm.Message — it goes through the SAME provider adapters. There is no
//     noa-specific wire path: harness/query.go requestMessages returns View's
//     output as req.Messages, and every adapter serializes req.Messages.
//  3. Each adapter has to carry a tool_result's images, since neither
//     Chat Completions' role:tool message nor Responses' function_call_output
//     takes anything but a string. Both re-attach them as a user turn right after
//     the tool item, and sanitizeOpenAIMessages keeps that turn tied to the tool
//     call it belongs to.
//
// The tests assert on the real HTTP body so a refactor that keeps the Go structs
// happy but drops the pixels on the wire still fails.

// f13PNG is a 1x1 PNG, base64 only (a data: URI is built by each adapter).
const f13PNG = "iVBORw0KGgoAAAANSUhEUgAAAAEAAAABCAYAAAAfFcSJAAAADUlEQVR42mP8z8BQDwAEhQGAhKmMIQAAAABJRU5ErkJggg=="

// f13History is the real shape of a screenshot read: user turn → Read call →
// tool_result carrying a caption plus the image.
func f13History() []llm.Message {
	return []llm.Message{
		userText("Look at the screenshot."),
		assistantWith(toolUse("t1", "Read", `{"file_path":"/shot.png"}`)),
		imageToolResult("t1", "[image /shot.png · image/png · 9 bytes]", f13PNG),
	}
}

// f13CaptureWire runs msgs through a REAL provider of the given format against a
// local server and returns the request body it put on the wire. Reaching the
// provider through NewProvider (not the unexported adapters) is deliberate: it is
// the path the host actually uses, so a change that swaps the wire format cannot
// pass these tests silently.
func f13CaptureWire(t *testing.T, format llm.Format, msgs []llm.Message) string {
	t.Helper()
	var got string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		raw, _ := io.ReadAll(r.Body)
		got = string(raw)
		w.Header().Set("content-type", "application/json")
		switch format {
		case llm.FormatOpenAIResponses:
			w.Write([]byte(`{"id":"r1","status":"completed","output":[{"type":"message","role":"assistant","content":[{"type":"output_text","text":"ok"}]}],"usage":{"input_tokens":1,"output_tokens":1}}`))
		case llm.FormatAnthropic:
			w.Write([]byte(`{"id":"m1","type":"message","role":"assistant","content":[{"type":"text","text":"ok"}],"stop_reason":"end_turn","usage":{"input_tokens":1,"output_tokens":1}}`))
		default:
			w.Write([]byte(`{"choices":[{"message":{"content":"ok"},"finish_reason":"stop"}],"usage":{"prompt_tokens":1,"completion_tokens":1}}`))
		}
	}))
	defer srv.Close()

	p, err := llm.NewProvider(llm.Config{Format: format, BaseURL: srv.URL, APIKey: "k", Model: "m"})
	if err != nil {
		t.Fatalf("NewProvider(%s): %v", format, err)
	}
	// A decode error is irrelevant — the body was already captured above.
	_, _, _, _ = p.Complete(context.Background(), llm.CompletionRequest{Messages: msgs})
	if got == "" {
		t.Fatalf("%s: no request body captured", format)
	}
	return got
}

// f13View builds the request array noa would send for history, asserting on the
// way that Reassemble really did re-nest the image in the tool_result — otherwise
// the wire assertions below could pass for the wrong reason (e.g. the image
// escaping to a top-level block).
func f13View(t *testing.T, history []llm.Message) []llm.Message {
	t.Helper()
	view := simSession(t, 200_000).View(history)
	nested := 0
	for _, m := range view {
		for _, b := range m.Content {
			for _, inner := range b.Content {
				if inner.Type == llm.BlockImage && inner.Data == f13PNG {
					nested++
				}
			}
		}
	}
	if nested != 1 {
		t.Fatalf("Reassemble nested %d image(s) in a tool_result, want 1: %+v", nested, view)
	}
	return view
}

// TestNoaViewKeepsToolResultImageOnEveryWire is the headline invariant: after a
// full noa round trip, all three formats still put the tool_result's pixels on the
// wire. Before the multimodal work the projection was lossy in a way only this
// end-to-end assertion catches.
func TestNoaViewKeepsToolResultImageOnEveryWire(t *testing.T) {
	for _, format := range []llm.Format{llm.FormatOpenAI, llm.FormatOpenAIResponses, llm.FormatAnthropic} {
		t.Run(string(format), func(t *testing.T) {
			raw := f13CaptureWire(t, format, f13View(t, f13History()))
			if !strings.Contains(raw, f13PNG) {
				t.Fatalf("the image never reached the provider: %s", raw)
			}
			// Each adapter encodes the payload its own way: the OpenAI formats
			// build a data: URI, Anthropic a source object. Both must be base64.
			wantEncoding := `"type":"base64"`
			if format != llm.FormatAnthropic {
				wantEncoding = "base64,"
			}
			if !strings.Contains(raw, wantEncoding) {
				t.Fatalf("image payload is not marked base64 (%s): %s", wantEncoding, raw)
			}
			// The caption the projection kept must ride along; losing it would
			// tell the model a screenshot exists but not which one.
			if !strings.Contains(raw, "shot.png") {
				t.Fatalf("the tool result's text was dropped: %s", raw)
			}
		})
	}
}

// TestNoaViewImageTurnStaysPairedToItsToolCall pins the sanitizer invariant on a
// noa-built view: on the OpenAI formats an image inside a tool_result travels as a
// separate user turn, so that turn must always sit immediately after the tool
// message it belongs to. A stranded image turn (the failure the ImageForToolCall
// marker and sanitize Pass 2 exist to prevent) would show up here.
func TestNoaViewImageTurnStaysPairedToItsToolCall(t *testing.T) {
	for _, format := range []llm.Format{llm.FormatOpenAI, llm.FormatOpenAIResponses} {
		t.Run(string(format), func(t *testing.T) {
			raw := f13CaptureWire(t, format, f13View(t, f13History()))

			var body struct {
				Messages []struct {
					Role       string          `json:"role"`
					Content    json.RawMessage `json:"content"`
					ToolCallID string          `json:"tool_call_id"`
				} `json:"messages"`
				Input []struct {
					Type    string          `json:"type"`
					Role    string          `json:"role"`
					Content json.RawMessage `json:"content"`
					CallID  string          `json:"call_id"`
				} `json:"input"`
			}
			if err := json.Unmarshal([]byte(raw), &body); err != nil {
				t.Fatalf("decode %s body: %v", format, err)
			}

			type item struct {
				role, toolCallID string
				hasImage         bool
				answered         bool // the tool answer this item is attached to
			}
			var items []item
			if format == llm.FormatOpenAIResponses {
				for _, it := range body.Input {
					items = append(items, item{
						role:       it.Role,
						answered:   it.Type == "function_call_output" && it.CallID == "t1",
						hasImage:   strings.Contains(string(it.Content), f13PNG),
						toolCallID: it.CallID,
					})
				}
			} else {
				for _, m := range body.Messages {
					items = append(items, item{
						role:       m.Role,
						toolCallID: m.ToolCallID,
						hasImage:   strings.Contains(string(m.Content), f13PNG),
						answered:   m.Role == "tool" && m.ToolCallID == "t1",
					})
				}
			}

			// The tool answer must be present, and the image must ride in the item
			// that directly follows it — never alone, never on an assistant turn.
			answerAt, imageAt := -1, -1
			for i, it := range items {
				if it.answered {
					answerAt = i
				}
				if it.hasImage {
					if imageAt >= 0 {
						t.Fatalf("%s: more than one image carrier: %+v", format, items)
					}
					imageAt = i
					if it.role == "assistant" {
						t.Fatalf("%s: image landed on an assistant turn: %+v", format, items)
					}
				}
			}
			if answerAt < 0 {
				t.Fatalf("%s: the tool result is missing entirely: %+v", format, items)
			}
			if imageAt != answerAt+1 {
				t.Fatalf("%s: image carrier at %d, tool answer at %d — want it immediately after: %+v",
					format, imageAt, answerAt, items)
			}
		})
	}
}

// TestNoaViewAnthropicKeepsImageInsideToolResult is the format-specific half of
// the same invariant: Anthropic supports a tool_result content array natively, so
// there the image must stay INSIDE the tool_result rather than being re-attached
// as a sibling turn. Moving it out would be a behaviour change for a provider that
// never needed one.
func TestNoaViewAnthropicKeepsImageInsideToolResult(t *testing.T) {
	raw := f13CaptureWire(t, llm.FormatAnthropic, f13View(t, f13History()))

	var body struct {
		Messages []struct {
			Role    string `json:"role"`
			Content []struct {
				Type      string `json:"type"`
				ToolUseID string `json:"tool_use_id"`
				Content   []struct {
					Type   string `json:"type"`
					Source *struct {
						Data string `json:"data"`
					} `json:"source"`
				} `json:"content"`
			} `json:"content"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatalf("decode body: %v (%s)", err, raw)
	}
	for _, m := range body.Messages {
		for _, b := range m.Content {
			if b.Type != "tool_result" {
				continue
			}
			if b.ToolUseID != "t1" {
				continue
			}
			for _, inner := range b.Content {
				if inner.Type == "image" && inner.Source != nil && inner.Source.Data == f13PNG {
					return // exactly the wire shape required
				}
			}
			t.Fatalf("tool_result for t1 carries no image block: %s", raw)
		}
	}
	t.Fatalf("no tool_result for t1 on the wire: %s", raw)
}

// TestNoaViewKeepsTwoToolResultImagesInOrder covers the multi-image turn: the two
// results of one assistant turn each carry their own image, and each must be
// re-attached to its OWN call rather than merged or swapped.
func TestNoaViewKeepsTwoToolResultImagesInOrder(t *testing.T) {
	second := strings.Repeat("QkJDRA", 40)
	history := []llm.Message{
		userText("Look at both screenshots."),
		assistantWith(
			toolUse("t1", "Read", `{"file_path":"/a.png"}`),
			toolUse("t2", "Read", `{"file_path":"/b.png"}`),
		),
		{Role: llm.RoleUser, Content: []llm.ContentBlock{
			{Type: llm.BlockToolResult, ToolUseID: "t1", Content: []llm.ContentBlock{
				llm.TextBlock("first"), llm.ImageBlock(llm.ImagePNG, f13PNG)}},
			{Type: llm.BlockToolResult, ToolUseID: "t2", Content: []llm.ContentBlock{
				llm.TextBlock("second"), llm.ImageBlock(llm.ImagePNG, second)}},
		}},
	}

	raw := f13CaptureWire(t, llm.FormatOpenAI, simSession(t, 200_000).View(history))
	var body struct {
		Messages []struct {
			Role       string          `json:"role"`
			Content    json.RawMessage `json:"content"`
			ToolCallID string          `json:"tool_call_id"`
		} `json:"messages"`
	}
	if err := json.Unmarshal([]byte(raw), &body); err != nil {
		t.Fatalf("decode body: %v (%s)", err, raw)
	}

	// Expected: tool(t1), image(f13PNG), tool(t2), image(second).
	wantTools := []string{"t1", "t2"}
	wantImages := []string{f13PNG, second}
	var gotTools, gotImages []string
	for _, m := range body.Messages {
		if m.Role == "tool" {
			gotTools = append(gotTools, m.ToolCallID)
			continue
		}
		if strings.Contains(string(m.Content), "image_url") {
			for _, p := range wantImages {
				if strings.Contains(string(m.Content), p) {
					gotImages = append(gotImages, p)
				}
			}
		}
	}
	if strings.Join(gotTools, ",") != strings.Join(wantTools, ",") {
		t.Fatalf("tool answers = %v, want %v (%s)", gotTools, wantTools, raw)
	}
	if strings.Join(gotImages, ",") != strings.Join(wantImages, ",") {
		t.Fatalf("images = %d in order %v, want %v (%s)", len(gotImages), gotImages, wantImages, raw)
	}
}

// TestNoaViewOrphanedResultDoesNotStrandImage: when the tool call that produced a
// result is gone from the history, the result is dropped — and its image must go
// with it rather than becoming a picture with no visible cause. The check is on
// the wire, because that is where a stranded turn would confuse the model.
func TestNoaViewOrphanedResultDoesNotStrandImage(t *testing.T) {
	history := []llm.Message{
		userText("Look at the screenshot."),
		imageToolResult("t1", "[image /shot.png · image/png · 9 bytes]", f13PNG),
	}
	raw := f13CaptureWire(t, llm.FormatOpenAI, simSession(t, 200_000).View(history))

	if strings.Contains(raw, "image_url") && !strings.Contains(raw, `"role":"tool"`) {
		t.Fatalf("stranded image turn with no tool message: %s", raw)
	}
	// Whatever else happens, an image may never outlive its authorising call.
	if n := strings.Count(raw, f13PNG); n > 0 {
		t.Fatalf("an orphaned tool_result's image reached the wire %d time(s): %s", n, raw)
	}
}
