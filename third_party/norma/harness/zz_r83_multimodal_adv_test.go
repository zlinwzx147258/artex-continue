package harness

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/compaction"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

// R83 adversarial probe of the multi-image / compaction / hook interaction.
//
// F134 verified this with ONE image shape (88-byte PNG) and asserted the wire
// count. This probe attacks it with REAL, LARGE, DIFFERENT images and checks the
// payload BYTES, not just the block count — a compaction that kept a placeholder
// or re-encoded a payload would still pass a count-only assertion.

func r83Assets(t *testing.T) string {
	t.Helper()
	dir := os.Getenv("R83_ASSETS")
	if dir == "" {
		t.Skip("R83_ASSETS not set; skipping local multimodal corpus test")
	}
	if _, err := os.Stat(dir); err != nil {
		t.Skipf("R83 corpus missing (%v)", err)
	}
	return dir
}

// r83LoopModel drives a scripted sequence of Read calls, then ends the turn. It
// records every request the loop built, so the payloads can be re-derived.
type r83LoopModel struct {
	reqs  []llm.CompletionRequest
	files []string
	turns int
}

func (m *r83LoopModel) call(_ context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	m.reqs = append(m.reqs, req)
	i := m.turns
	m.turns++
	var evs []llm.StreamEvent
	if i < len(m.files) {
		id := fmt.Sprintf("call%d", i)
		evs = []llm.StreamEvent{
			{Type: llm.SEToolUseStart, ToolID: id, ToolName: "Read"},
			{Type: llm.SEToolInputJSON, Text: fmt.Sprintf(`{"file_path":%q}`, m.files[i])},
			{Type: llm.SEMessageDelta, StopReason: "tool_use"},
			{Type: llm.SEMessageStop},
		}
	} else {
		evs = []llm.StreamEvent{
			{Type: llm.SETextDelta, Text: "done"},
			{Type: llm.SEMessageDelta, StopReason: "end_turn"},
			{Type: llm.SEMessageStop},
		}
	}
	return func(yield func(llm.StreamEvent, error) bool) {
		for _, e := range evs {
			if !yield(e, nil) {
				return
			}
		}
	}
}

// r83WalkPayloads collects every base64 image payload, with the sha256 of its
// DECODED bytes, and the text of every text block, from a built request.
func r83WalkPayloads(msgs []llm.Message) (hashes []string, texts []string) {
	var walk func([]llm.ContentBlock)
	walk = func(bs []llm.ContentBlock) {
		for _, b := range bs {
			switch b.Type {
			case llm.BlockImage:
				raw, err := base64.StdEncoding.DecodeString(b.Data)
				if err != nil {
					hashes = append(hashes, "BAD_BASE64")
					continue
				}
				s := sha256.Sum256(raw)
				hashes = append(hashes, fmt.Sprintf("%s:%d", hex.EncodeToString(s[:])[:16], len(raw)))
			case llm.BlockText:
				texts = append(texts, b.Text)
			case llm.BlockToolResult:
				walk(b.Content)
			}
		}
	}
	for _, m := range msgs {
		walk(m.Content)
	}
	return
}

func r83FileHashes(t *testing.T, dir string, names []string) map[string]string {
	t.Helper()
	out := make(map[string]string, len(names))
	for _, n := range names {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		s := sha256.Sum256(b)
		out[n] = fmt.Sprintf("%s:%d", hex.EncodeToString(s[:])[:16], len(b))
	}
	return out
}

// TestR83TenMixedImagesReachTheWire: ten DIFFERENT real images (PNG, JPEG, WebP,
// GIF, plus a 5 MiB one) read in one live loop. Every distinct payload must be
// present in the last request the model receives, byte for byte.
func TestR83TenMixedImagesReachTheWire(t *testing.T) {
	dir := r83Assets(t)
	names := []string{
		"f.png", "f.jpg", "f.webp", "f.gif", "p1x1.png",
		"flat4000.png", "thin1x5000.png", "transparent.png", "p16.png", "noise1k.png",
	}
	m := &r83LoopModel{files: names}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("look at my ten screenshots")},
		Tools:          tool.NewRegistry(tool.NewRead()),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     dir,
		Compactor:      compaction.New(compaction.Config{ContextWindow: 200000, MaxOutputTokens: 2000}, nil),
	}
	term := drain(t, in, QueryDeps{CallModel: m.call})
	if term.Reason != ReasonCompleted {
		t.Fatalf("loop did not complete: %v", term.Reason)
	}
	last := m.reqs[len(m.reqs)-1]
	hashes, _ := r83WalkPayloads(last.Messages)
	want := r83FileHashes(t, dir, names)
	if len(hashes) != len(names) {
		t.Errorf("final request carries %d image payloads for %d Read calls", len(hashes), len(names))
	}
	seen := map[string]int{}
	for _, h := range hashes {
		seen[h]++
	}
	for _, n := range names {
		if seen[want[n]] == 0 {
			t.Errorf("%s (%s) never reached the model", n, want[n])
		}
	}
	t.Logf("MULTI  10 distinct images -> %d payloads in the final request, all %d distinct file hashes present", len(hashes), len(want))
	var total int
	for _, h := range hashes {
		if i := strings.LastIndex(h, ":"); i > 0 {
			var n int
			fmt.Sscanf(h[i+1:], "%d", &n)
			total += n
		}
	}
	t.Logf("MULTI  decoded payload bytes in that request: %d (no re-encoding: every hash matches the file on disk)", total)
}

// TestR83MicroCompactKeepsLargeImagesAndMarkerIsWellFormed attacks F119 with a
// big payload and a small window: the marker text must be exactly the shared
// constant, the pixels must be byte-identical, and the tool_use/tool_result
// pairing must survive so the adapters can still render the turn.
func TestR83MicroCompactKeepsLargeImagesAndMarkerIsWellFormed(t *testing.T) {
	dir := r83Assets(t)
	// Five oversized-ish reads then a sixth keeps the two biggest in play. The
	// window is small enough that MicroCompact fires (window*0.6) but the
	// predictive AutoCompact gate is given no summarizer, so only micro runs.
	names := []string{"noise1k.png", "flat4000.png", "f.png", "f.jpg", "f.webp", "f.gif", "thin1x5000.png", "exact5MiB.png"}
	m := &r83LoopModel{files: names}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("big pictures")},
		Tools:          tool.NewRegistry(tool.NewRead()),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     dir,
		// window 12000 ⇒ effective 10000, micro band at 6000 tokens. Each image is
		// charged a flat 1600 tokens, so seven of them (11200) cross the band while
		// AutoCompact stays dormant (no summarizer ⇒ disabled).
		Compactor: compaction.New(compaction.Config{ContextWindow: 12000, MaxOutputTokens: 2000, KeepRecent: 8}, nil),
	}
	term := drain(t, in, QueryDeps{CallModel: m.call})
	if term.Reason != ReasonCompleted {
		t.Fatalf("loop did not complete: %v", term.Reason)
	}
	last := m.reqs[len(m.reqs)-1]
	hashes, texts := r83WalkPayloads(last.Messages)
	want := r83FileHashes(t, dir, names)

	// The cheapest image must NOT be dropped just because it is small: MicroCompact
	// sheds text, never pixels.
	for _, n := range []string{"f.png", "f.jpg", "f.webp", "f.gif"} {
		found := false
		for _, h := range hashes {
			if h == want[n] {
				found = true
			}
		}
		if !found {
			t.Errorf("%s vanished from the request under MicroCompact (%d payloads present)", n, len(hashes))
		}
	}
	// Marker format: the shared constant, not a paraphrase.
	const marker = "[Old tool result content cleared]"
	markers := 0
	for _, s := range texts {
		if strings.Contains(s, marker) {
			markers++
		}
	}
	if markers > 0 {
		for _, s := range texts {
			if strings.Contains(strings.ToLower(s), "cleared") && !strings.Contains(s, marker) {
				t.Errorf("a cleared result used wording other than the shared marker: %q", s)
			}
		}
	}
	// Pairing: every tool_result must still answer a tool_use with the same id.
	uses := map[string]bool{}
	for _, msg := range last.Messages {
		for _, b := range msg.Content {
			if b.Type == llm.BlockToolUse {
				uses[b.ID] = true
			}
		}
	}
	for _, msg := range last.Messages {
		for _, b := range msg.Content {
			if b.Type == llm.BlockToolResult && !uses[b.ToolUseID] {
				t.Errorf("orphaned tool_result %q after compaction — the adapters cannot render it", b.ToolUseID)
			}
		}
	}
	t.Logf("MICRO  %d reads, window 12000 → final request %d payloads, %d cleared markers, pairing intact",
		len(names), len(hashes), markers)
}

// TestR83MicroCompactIdempotentOnLargePayloads: the "already cleared" form must be
// recognised with a multi-megabyte payload too, so a second pass reports no change.
func TestR83MicroCompactIdempotentOnLargePayloads(t *testing.T) {
	dir := r83Assets(t)
	c := compaction.New(compaction.Config{ContextWindow: 12000, MaxOutputTokens: 2000}, nil)
	var msgs []llm.Message
	msgs = append(msgs, llm.UserText("pictures"))
	names := []string{"noise1k.png", "flat4000.png", "f.png", "f.jpg", "f.webp", "f.gif", "noise1k.png", "exact5MiB.png"}
	for i, n := range names {
		b, err := os.ReadFile(filepath.Join(dir, n))
		if err != nil {
			t.Fatal(err)
		}
		id := fmt.Sprintf("c%d", i)
		msgs = append(msgs, llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{
			{Type: llm.BlockToolUse, ID: id, Name: "Read", Input: json.RawMessage(`{"file_path":"` + n + `"}`)},
		}})
		msgs = append(msgs, llm.Message{Role: llm.RoleUser, Content: []llm.ContentBlock{{
			Type: llm.BlockToolResult, ToolUseID: id,
			Content: []llm.ContentBlock{
				llm.TextBlock("[image " + n + " · image/png · " + fmt.Sprint(len(b)) + " bytes]"),
				llm.ImageBlock(llm.ImagePNG, base64.StdEncoding.EncodeToString(b)),
			},
		}}})
	}
	first := c.Pre(context.Background(), msgs, 0)
	if len(first) == len(msgs) {
		// Pre may return a new slice with the same length; compare content instead.
		if fmt.Sprint(first) == fmt.Sprint(msgs) {
			t.Fatalf("MicroCompact never fired at window 12000 with %d images", len(names))
		}
	}
	h1, _ := r83WalkPayloads(first)
	second := c.Pre(context.Background(), first, 0)
	h2, _ := r83WalkPayloads(second)
	if fmt.Sprint(h1) != fmt.Sprint(h2) {
		t.Errorf("second pass changed the payloads: %v -> %v", h1, h2)
	}
	if fmt.Sprint(first) != fmt.Sprint(second) {
		t.Errorf("second pass was not a no-op on a multi-megabyte cleared-with-images form")
	}
	t.Logf("MICRO  %d images: pass1 %d payloads, pass2 %d payloads, pass2 byte-identical (idempotent)", len(names), len(h1), len(h2))
}

// r83Hook records what PostToolUse was handed, so an image's base64 cannot leak
// into the persisted activity record by accident.
type r83Hook struct {
	results []string
}

func (h *r83Hook) PreToolUse(context.Context, string, []byte) (bool, string, []byte) {
	return false, "", nil
}
func (h *r83Hook) PostToolUse(_ context.Context, _ string, _, result []byte, _ bool) {
	var s string
	if err := json.Unmarshal(result, &s); err == nil {
		h.results = append(h.results, s)
	}
}
func (h *r83Hook) Stop(context.Context, []llm.Message) (bool, []string, string) {
	return false, nil, ""
}

// TestR83PostToolUseHookNeverSeesPixels: the hook payload is persisted to logs and
// activity records, so a multi-megabyte base64 image must arrive as a placeholder.
func TestR83PostToolUseHookNeverSeesPixels(t *testing.T) {
	dir := r83Assets(t)
	full, err := os.ReadFile(filepath.Join(dir, "noise1k.png"))
	if err != nil {
		t.Fatal(err)
	}
	b64 := base64.StdEncoding.EncodeToString(full)
	h := &r83Hook{}
	m := &r83LoopModel{files: []string{"noise1k.png", "photo2000x1500.jpg"}}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("look")},
		Tools:          tool.NewRegistry(tool.NewRead()),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     dir,
		Hooks:          h,
	}
	term := drain(t, in, QueryDeps{CallModel: m.call})
	if term.Reason != ReasonCompleted {
		t.Fatalf("loop did not complete: %v", term.Reason)
	}
	if len(h.results) < 2 {
		t.Fatalf("hook saw %d results, want at least 2", len(h.results))
	}
	for i, s := range h.results {
		if strings.Contains(s, b64[:64]) {
			t.Fatalf("hook result %d contains raw image base64 (it is persisted!)", i)
		}
		if n := len(s); n > 4096 {
			t.Errorf("hook result %d is %d bytes; the placeholder must keep it short", i, n)
		}
		if !strings.Contains(s, "image/") {
			t.Errorf("hook result %d does not say an image was there: %q", i, s)
		}
	}
	t.Logf("HOOK   %d results: max %d bytes, no base64, each names its media type — the persisted copy stays small",
		len(h.results), r83MaxLen(h.results))
}

func r83MaxLen(ss []string) int {
	n := 0
	for _, s := range ss {
		if len(s) > n {
			n = len(s)
		}
	}
	return n
}

// TestR83AutoCompactLosesImagesReproduced: F134 says AutoCompact drops images by
// design (12 -> 4). Reproduce it with real files and report where the pixels go,
// because "by design" and "the user is never told" are different claims.
func TestR83AutoCompactLosesImagesReproduced(t *testing.T) {
	dir := r83Assets(t)
	names := []string{"f.png", "f.jpg", "f.webp", "f.gif", "p1x1.png", "flat4000.png", "thin1x5000.png", "transparent.png"}
	m := &r83LoopModel{files: names}
	summarized := 0
	summarizer := func(_ context.Context, msgs []llm.Message) (string, error) {
		h, _ := r83WalkPayloads(msgs)
		summarized += len(h)
		return "summary of earlier turns", nil
	}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("look at my pictures")},
		Tools:          tool.NewRegistry(tool.NewRead()),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     dir,
		Compactor:      compaction.New(compaction.Config{ContextWindow: 30000, MaxOutputTokens: 2000, KeepRecent: 4}, summarizer),
	}
	term := drain(t, in, QueryDeps{CallModel: m.call})
	if term.Reason != ReasonCompleted {
		t.Fatalf("loop did not complete: %v", term.Reason)
	}
	last := m.reqs[len(m.reqs)-1]
	hashes, _ := r83WalkPayloads(last.Messages)
	// What actually leaves the wire: the API view after the boundary.
	api := llm.MessagesForAPI(last.Messages)
	apiHashes, _ := r83WalkPayloads(api)
	t.Logf("AUTO   %d reads → last request %d payloads (API view after boundary: %d); summary pass saw %d payloads",
		len(names), len(hashes), len(apiHashes), summarized)
	if apiHashes != nil && len(apiHashes) == len(names) {
		t.Logf("AUTO   AutoCompact did NOT drop any image in this configuration")
	}
	// The important thing to record: whether the summary stage was given pixels.
	if summarized == 0 {
		t.Logf("AUTO   the summarizer received NO pixels — a summary cannot describe what it was never shown")
	}
}
