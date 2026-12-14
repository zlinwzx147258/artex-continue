package harness

import (
	"context"
	"encoding/base64"
	"fmt"
	"iter"
	"os"
	"path/filepath"
	"testing"

	"github.com/Autumn-27/norma/compaction"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

// e2ePNG is a structurally complete 64x64 PNG: Read's integrity check requires the
// IEND chunk, so a truncated fixture would take the refusal path instead of the
// image path and the test would prove nothing.
const e2ePNG = "iVBORw0KGgoAAAANSUhEUgAAAEAAAABAAQMAAACQp+OdAAAAA1BMVEX///+nxBvIAAAAEUlEQVR4nGP4z8DAwMDAxAQAEgAB/5b2jQAAAABJRU5ErkJggg=="

// imageReadModel drives imageReadTurns real Read calls, then one text turn, while
// recording every request the loop built.
type imageReadModel struct {
	reqs  []llm.CompletionRequest
	turns int
	limit int
}

func (m *imageReadModel) call(_ context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	m.reqs = append(m.reqs, req)
	i := m.turns
	m.turns++
	var evs []llm.StreamEvent
	if i < m.limit {
		id := fmt.Sprintf("call%d", i)
		evs = []llm.StreamEvent{
			{Type: llm.SEToolUseStart, ToolID: id, ToolName: "Read"},
			{Type: llm.SEToolInputJSON, Text: fmt.Sprintf(`{"file_path":"shot%d.png"}`, i)},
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

// wireImages counts image blocks in a request, including one nested in a
// tool_result (the shape the Read tool returns).
func wireImages(msgs []llm.Message) int {
	n := 0
	var walk func([]llm.ContentBlock)
	walk = func(bs []llm.ContentBlock) {
		for _, b := range bs {
			switch b.Type {
			case llm.BlockImage:
				n++
			case llm.BlockToolResult:
				walk(b.Content)
			}
		}
	}
	for _, m := range msgs {
		walk(m.Content)
	}
	return n
}

// TestMicroCompactionKeepsImagesThroughLiveLoop is R65's experiment run through the
// REAL trigger path: harness/query.go calls Compactor.Pre on every turn, the actual
// Read tool returns pixels, and MicroCompact runs at the band above
// window*0.6 (so it is live, not dormant). Before the fix 12 images left the request
// as 5; the request the fake model receives must now carry all 12.
//
// The gate is placed so MicroCompact fires WITHOUT AutoCompact: AutoCompact
// summarizes the head behind a new boundary and drops those pixels by design, which
// would mask what this test is about.
func TestMicroCompactionKeepsImagesThroughLiveLoop(t *testing.T) {
	const n = 12
	dir := t.TempDir()
	raw, err := base64.StdEncoding.DecodeString(e2ePNG)
	if err != nil {
		t.Fatal(err)
	}
	for i := range n {
		if err := os.WriteFile(filepath.Join(dir, fmt.Sprintf("shot%d.png", i)), raw, 0o644); err != nil {
			t.Fatal(err)
		}
	}
	m := &imageReadModel{limit: n}
	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("look at my 12 screenshots")},
		Tools:          tool.NewRegistry(tool.NewRead()),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     dir,
		// Small window ⇒ the MicroCompact band (window*0.6) is crossed while the
		// images are being read, and AutoCompact (window − reserve − buffer) is not.
		Compactor: compaction.New(compaction.Config{
			ContextWindow: 30000, MaxOutputTokens: 2000, KeepRecent: 8,
		}, nil),
	}
	term := drain(t, in, QueryDeps{CallModel: m.call})
	if term.Reason != ReasonCompleted {
		t.Fatalf("loop did not complete: %v", term.Reason)
	}
	last := m.reqs[len(m.reqs)-1]
	if got := wireImages(last.Messages); got != n {
		t.Fatalf("final request carries %d of %d images — the model was shown fewer pictures than the user sent", got, n)
	}
}
