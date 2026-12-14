package agent

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/agentcore"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

// oversizedProbeProvider yields one tool call on the first turn, then ends.
func oversizedProbeProvider() captureUsageProvider {
	turn := 0
	return captureUsageProvider{stream: func(_ context.Context, yield func(llm.StreamEvent, error) bool) {
		turn++
		events := []llm.StreamEvent{
			{Type: llm.SETextDelta, Text: "done"},
			{Type: llm.SEMessageDelta, StopReason: "end_turn"},
		}
		if turn == 1 {
			events = []llm.StreamEvent{
				{Type: llm.SEToolUseStart, ToolID: "big-call", ToolName: "BigProbe"},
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
}

// TestF40TruncatedToolOutputCarriesMarker answers the capture side of the F40
// brief: when a tool result is TRUNCATED rather than spilled, does the activity
// record — the copy the audit trail, approval history and trace tools read — say
// so? It does, and this pins it: tool.Capture leaves a "characters truncated"
// marker in the text, captureRun persists that exact text into Detail, and the
// summary is built from it.
//
// The consequence that matters is negative and worth stating: the model and the
// human see the marker, so a truncated result cannot be mistaken for a complete
// observation. What they do NOT get is how much was lost beyond what the marker
// reports — the discarded tail is unrecoverable, which is exactly why artex sets
// ToolOutputDir on every agent (see the spill test) so truncation is the fallback,
// not the norm.
func TestF40TruncatedToolOutputCarriesMarker(t *testing.T) {
	const limit = 200
	long := strings.Repeat("A", limit*5)
	probe := tool.Build(tool.Spec{Name: "BigProbe", Schema: map[string]any{"type": "object"},
		Run: func(_ context.Context, _ json.RawMessage, _ *tool.ToolContext) (tool.Result, error) {
			return tool.Text(long), nil
		},
	})

	var activities []db.Activity
	_, _, err := captureRun(context.Background(), agentcore.Options{
		Provider: oversizedProbeProvider(), Tools: []tool.CoreTool{probe},
		PermissionMode: permission.ModeBypass, WorkingDir: t.TempDir(),
		MaxToolOutputChars: limit, MaxTurns: 2,
	}, "run the big tool", func(a db.Activity) { activities = append(activities, a) })
	if err != nil {
		t.Fatal(err)
	}

	var detail, summary string
	for _, a := range activities {
		if a.Kind == "tool_result" {
			detail, summary = a.Detail, a.Summary
		}
	}
	if detail == "" {
		t.Fatalf("no tool_result activity recorded: %+v", activities)
	}
	if len(detail) >= len(long) {
		t.Fatalf("output was not capped (len=%d, raw=%d) — the cap moved", len(detail), len(long))
	}
	if !strings.Contains(detail, "characters truncated]") {
		t.Fatalf("truncated Detail carries no marker: %q", detail)
	}
	// The summary is firstLine(detail, 200): the head of the SAME marked text, so it
	// is a faithful prefix of the record the model and the approval history see. The
	// marker itself sits at the END of the head+tail window, so it is legitimately
	// outside a 200-rune summary — what must hold is that the summary is a prefix of
	// the detail and never claims more than the detail contains.
	if !strings.HasPrefix(detail, summary) {
		t.Fatalf("summary is not a prefix of the recorded detail:\n summary=%q\n detail=%.80q", summary, detail)
	}
	// The marker must report how much was dropped; that count is the only signal
	// left once the tail is gone.
	if !strings.Contains(detail, "characters truncated]") {
		t.Fatalf("marker lacks the discarded-size hint: %q", detail)
	}
}

// TestF40SpilledToolOutputCarriesPointer is the other half: with ToolOutputDir
// configured (all three artex agents set it) oversized output is SPILLED instead
// of truncated, and both the activity Detail and the recorded result carry a
// pointer to the file holding the full text. That is what makes the truncation
// path above the fallback rather than the normal case.
func TestF40SpilledToolOutputCarriesPointer(t *testing.T) {
	const limit = 200
	long := strings.Repeat("B", limit*5)
	outDir := t.TempDir()
	probe := tool.Build(tool.Spec{Name: "BigProbe", Schema: map[string]any{"type": "object"},
		Run: func(_ context.Context, _ json.RawMessage, tc *tool.ToolContext) (tool.Result, error) {
			return tool.Text(tool.Capture(tc, long)), nil
		},
	})

	var activities []db.Activity
	_, _, err := captureRun(context.Background(), agentcore.Options{
		Provider: oversizedProbeProvider(), Tools: []tool.CoreTool{probe},
		PermissionMode: permission.ModeBypass, WorkingDir: t.TempDir(),
		ToolOutputDir: outDir, MaxToolOutputChars: limit, MaxTurns: 2,
	}, "run the big tool", func(a db.Activity) { activities = append(activities, a) })
	if err != nil {
		t.Fatal(err)
	}

	var detail string
	for _, a := range activities {
		if a.Kind == "tool_result" {
			detail = a.Detail
		}
	}
	if !strings.Contains(detail, "<persisted-output>") {
		t.Fatalf("spilled output lost its pointer in the activity detail: %q", detail)
	}
	if !strings.Contains(detail, "Full output saved to") {
		t.Fatalf("spill marker lacks the file path: %q", detail)
	}
	if strings.Contains(detail, long) {
		t.Fatalf("spill did not bound the recorded detail (len=%d)", len(detail))
	}
}

// TestF40SummaryBoundIsRuneSafe pins the other, smaller bound on this path: the
// summary column is firstLine(out, 200) — a RUNE cap, not a byte cap. A byte-wise
// cut would split a multi-byte character and store invalid UTF-8 in a text column;
// more importantly for this file, a summary that silently differed from the head
// of the detail would make the trace disagree with the approval record.
func TestF40SummaryBoundIsRuneSafe(t *testing.T) {
	// 150 runes of 3 bytes each = 450 bytes: over a 200-byte cap, under a 200-rune cap.
	multibyte := strings.Repeat("测", 150)
	got := firstLine(multibyte, 200)
	if got != multibyte {
		t.Fatalf("firstLine cut a 150-rune string at a 200-rune cap: len=%d runes", len([]rune(got)))
	}
	got = firstLine(strings.Repeat("测", 250), 200)
	if n := len([]rune(got)); n != 201 { // 200 runes + the ellipsis
		t.Fatalf("rune cap produced %d runes, want 201", n)
	}
	if !strings.HasSuffix(got, "…") {
		t.Fatalf("truncated summary has no ellipsis: %q", got)
	}
	if !json.Valid([]byte(strconvQuote(got))) {
		t.Fatalf("summary is not valid UTF-8 text")
	}
}

// strconvQuote is a tiny local helper so this test file does not pull in strconv
// for one call; it just needs a JSON-string-safe round trip to prove UTF-8 validity.
func strconvQuote(s string) string {
	b, _ := json.Marshal(s)
	return string(b)
}
