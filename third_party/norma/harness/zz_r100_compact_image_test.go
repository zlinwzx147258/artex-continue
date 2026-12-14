package harness

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/hex"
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

// R100 probe: the full geometry of AutoCompact's image loss, measured rather than
// argued, plus the two candidate mitigations (a) prompt line and (b) boundary
// telemetry. F134/R83 established the 12->4 count; this probe establishes WHERE
// the pixels go (which message index, which side of the boundary), how much the
// request actually shrinks, and whether the summarizer is even asked to describe
// what it is being shown.

// r100ImageModel drives N Read calls then ends the turn, recording every request.
type r100ImageModel struct {
	reqs  []llm.CompletionRequest
	files []string
	turns int
}

func (m *r100ImageModel) call(_ context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	m.reqs = append(m.reqs, req)
	i := m.turns
	m.turns++
	var evs []llm.StreamEvent
	if i < len(m.files) {
		evs = []llm.StreamEvent{
			{Type: llm.SEToolUseStart, ToolID: fmt.Sprintf("call%d", i), ToolName: "Read"},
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

// r100PayloadHashes returns the sha256 of every DECODED image payload in a request,
// flattened in encounter order. Hashing means a compaction that kept a placeholder
// or re-encoded bytes cannot pass.
func r100PayloadHashes(msgs []llm.Message) []string {
	var out []string
	var walk func([]llm.ContentBlock)
	walk = func(bs []llm.ContentBlock) {
		for _, b := range bs {
			switch b.Type {
			case llm.BlockImage:
				raw, err := base64.StdEncoding.DecodeString(b.Data)
				if err != nil {
					out = append(out, "BAD_BASE64")
					continue
				}
				sum := sha256.Sum256(raw)
				out = append(out, hex.EncodeToString(sum[:]))
			case llm.BlockToolResult:
				walk(b.Content)
			}
		}
	}
	for _, m := range msgs {
		walk(m.Content)
	}
	return out
}

// r100SourceHashes returns the sha256 of each source file, in read order.
func r100SourceHashes(t *testing.T, files []string, dir string) []string {
	t.Helper()
	out := make([]string, 0, len(files))
	for _, f := range files {
		raw, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			t.Fatal(err)
		}
		sum := sha256.Sum256(raw)
		out = append(out, hex.EncodeToString(sum[:]))
	}
	return out
}

// r100Summarizer returns a deterministic summarizer that records the messages it
// was handed, so the probe can prove the summarizer DID receive the pixels.
func r100Summarizer(seen *[]llm.Message) compaction.Summarizer {
	return func(_ context.Context, msgs []llm.Message) (string, error) {
		*seen = append(*seen, msgs...)
		return "Summary:\n- the user showed N pictures and asked about them", nil
	}
}

// TestR100AutoCompactImageGeometry — the CORE question: when AutoCompact fires,
// which messages keep their pixels and which lose them, and does the summarizer
// see them first?
func TestR100AutoCompactImageGeometry(t *testing.T) {
	const n = 40
	dir := t.TempDir()
	raw, err := base64.StdEncoding.DecodeString(e2ePNG)
	if err != nil {
		t.Fatal(err)
	}
	files := make([]string, n)
	for i := range n {
		files[i] = fmt.Sprintf("shot%d.png", i)
		if err := os.WriteFile(filepath.Join(dir, files[i]), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	src := r100SourceHashes(t, files, dir)

	var summarized []llm.Message
	m := &r100ImageModel{files: files}
	// KeepRecent=2: after 12 read pairs + 1 user text the tail keeps 2 messages,
	// so the 11-image head is summarized away and ~1 image survives.
	comp := compaction.New(compaction.Config{
		ContextWindow: 30000, MaxOutputTokens: 2000, KeepRecent: 2,
	}, r100Summarizer(&summarized))

	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("look at my 12 screenshots")},
		Tools:          tool.NewRegistry(tool.NewRead()),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     dir,
		Compactor:      comp,
	}
	term := drain(t, in, QueryDeps{CallModel: m.call})
	if term.Reason != ReasonCompleted {
		t.Fatalf("loop did not complete: %v", term.Reason)
	}

	// Per-turn cascade: how many messages/pixels each request carried. This shows
	// AutoCompact firing repeatedly (Pre runs before every model call), which is
	// what makes the loss gradual rather than a single cliff.
	for i, r := range m.reqs {
		nb := 0
		for _, msg := range r.Messages {
			if llm.IsBoundaryMarker(msg) {
				nb++
			}
		}
		t.Logf("R100 CASCADE: turn %2d: %3d msgs, %2d images, %d boundary marker(s)",
			i, len(r.Messages), wireImages(r.Messages), nb)
	}

	last := m.reqs[len(m.reqs)-1]
	got := r100PayloadHashes(last.Messages)
	t.Logf("R100 GEOMETRY: %d images read; final request carries %d payload(s)", n, len(got))

	// The recorded request is the API view (MessagesForAPI strips boundary markers),
	// so the visible image count is what matters — and it is bounded by geometry, not
	// by how many pictures the user sent.
	peak := 0
	for _, r := range m.reqs {
		if k := wireImages(r.Messages); k > peak {
			peak = k
		}
	}
	nb := 0
	for _, msg := range term.Messages {
		if llm.IsBoundaryMarker(msg) {
			nb++
		}
	}
	t.Logf("R100 GEOMETRY: visible images peaked at %d and ended at %d even though %d were read; "+
		"%d compaction boundary(ies) were inserted into the retained history",
		peak, len(got), n, nb)

	// The retained (full) history must still hold every pixel: compaction is
	// non-destructive, the pixels are merely hidden behind the boundary.
	full := term.Messages
	fullImgs := wireImages(full)
	t.Logf("R100 GEOMETRY: retained history (%d msgs) still holds %d payload(s) — non-destructive=%v",
		len(full), fullImgs, fullImgs == n)

	if len(got) >= n {
		t.Fatalf("AutoCompact did not fire (still %d images); geometry unmeasured", len(got))
	}
	if fullImgs != n {
		t.Fatalf("compaction LOST pixels from retained history: %d of %d", fullImgs, n)
	}
	if len(got) == 0 {
		t.Fatalf("final request carries no pixels at all")
	}
	for _, h := range got {
		if h == "BAD_BASE64" {
			t.Fatal("a surviving payload is not valid base64")
		}
		found := false
		for _, s := range src {
			if s == h {
				found = true
			}
		}
		if !found {
			t.Fatalf("surviving payload %s does not match any source file", h[:12])
		}
	}

	// Did the summarizer receive the pixels it is about to drop?
	sumImg := wireImages(summarized)
	t.Logf("R100 GEOMETRY: summarizer was handed %d payload(s) in %d messages — it CAN describe them",
		sumImg, len(summarized))
	if sumImg == 0 {
		t.Fatalf("summarizer never saw an image, yet pixels left the request")
	}
}

// TestR100SummaryPromptNeverMentionsImages — mitigation (a) starts from the claim
// that the summary prompt asks for images to be described. It does not: the
// shipped prompt (noToolsPreamble + baseCompactPrompt + noToolsTrailer) has no
// image/screenshot/picture wording at all, so a summary is free to omit every
// picture it was shown.
func TestR100SummaryPromptNeverMentionsImages(t *testing.T) {
	// compactPrompt is unexported; probe it through the public summarizer by
	// capturing the request the provider receives.
	cap := &r100CaptureProvider{}
	sum := compaction.ProviderSummarizer(cap, 8000, true)
	if _, err := sum(context.Background(), []llm.Message{llm.UserText("(head)")}); err != nil {
		t.Fatal(err)
	}
	if len(cap.reqs) != 1 {
		t.Fatalf("want 1 summary request, got %d", len(cap.reqs))
	}
	req := cap.reqs[0]
	var prompt string
	for _, m := range req.Messages {
		if m.Role == llm.RoleUser {
			prompt = m.Text()
		}
	}
	if prompt == "" {
		t.Fatal("summary request carries no user prompt")
	}
	low := strings.ToLower(prompt)
	for _, want := range []string{"image", "picture", "screenshot", "attachment", "图片", "截图"} {
		t.Logf("R100 PROMPT: summary prompt mentions %-10q = %v", want, strings.Contains(low, want))
	}
	if strings.Contains(low, "image") || strings.Contains(low, "screenshot") || strings.Contains(low, "picture") {
		t.Skip("prompt has since gained image wording; mitigation (a) may already be unnecessary")
	}
	t.Logf("R100 PROMPT: summary prompt = %d chars; NO image wording — a summary may legally omit every picture", len(prompt))
}

// r100CaptureProvider records the requests the summarizer issues.
type r100CaptureProvider struct{ reqs []llm.CompletionRequest }

func (p *r100CaptureProvider) Name() string { return "capture" }
func (p *r100CaptureProvider) Complete(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.reqs = append(p.reqs, req)
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("Summary:\n- x")}}, "", llm.Usage{}, nil
}
func (p *r100CaptureProvider) Stream(_ context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	p.reqs = append(p.reqs, req)
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "Summary:\n- x"}, nil)
		yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
	}
}
