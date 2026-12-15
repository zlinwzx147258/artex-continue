package harness

import (
	"context"
	"encoding/json"
	"iter"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/compaction"
	"github.com/Autumn-27/norma/llm"
	"github.com/Autumn-27/norma/permission"
	"github.com/Autumn-27/norma/tool"
)

// F405: Settlement must keep req.Tools byte-identical across main and settlement
// turns while rejecting DisabledTools at runtime, AND mark the settlement prompt
// as HarnessInjected so OpenAI wire adapters fold it onto the preceding tool turn.
func TestF405SettlementStableToolsAndHarnessInjected(t *testing.T) {
	var rawTools [][]byte
	turns := [][]llm.StreamEvent{
		toolTurn("t1", "Bash", `{"command":"echo ok"}`),
		toolTurn("t2", "Bash", `{"command":"echo should-be-blocked"}`),
		textTurn("checkpoint complete"),
	}
	call := func(_ context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
		b, err := json.Marshal(req.Tools)
		if err != nil {
			t.Fatalf("marshal tools: %v", err)
		}
		idx := len(rawTools)
		rawTools = append(rawTools, b)
		evs := turns[idx]
		return func(yield func(llm.StreamEvent, error) bool) {
			for _, ev := range evs {
				if !yield(ev, nil) {
					return
				}
			}
		}
	}

	in := QueryInput{
		Messages:       []llm.Message{llm.UserText("audit")},
		Tools:          tool.NewRegistry(tool.NewBash(), tool.NewRead()),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		MaxTurns:       1,
		Settlement: &Settlement{
			Prompt:        "WRAP_UP write back findings",
			MaxTurns:      2,
			DisabledTools: []string{"Bash"},
		},
	}
	term := drain(t, in, QueryDeps{CallModel: call})
	if term.Reason != ReasonMaxTurns {
		t.Fatalf("reason=%v, want ReasonMaxTurns", term.Reason)
	}
	if len(rawTools) != 3 {
		t.Fatalf("expected 3 calls, got %d", len(rawTools))
	}
	if string(rawTools[0]) != string(rawTools[1]) || string(rawTools[1]) != string(rawTools[2]) {
		t.Fatalf("F405: req.Tools mutated across settlement:\nmain=%s\nsettle1=%s\nsettle2=%s",
			rawTools[0], rawTools[1], rawTools[2])
	}

	var sawInjectedSettle, sawBlocked bool
	for _, m := range term.Messages {
		if strings.Contains(m.Text(), "WRAP_UP") && llm.IsHarnessInjected(m) {
			sawInjectedSettle = true
		}
		for _, b := range m.Content {
			if b.Type == llm.BlockToolResult && b.ToolUseID == "t2" && b.IsError &&
				len(b.Content) > 0 && strings.Contains(b.Content[0].Text, "not permitted") {
				sawBlocked = true
			}
		}
	}
	if !sawInjectedSettle {
		t.Fatal("settlement prompt must be marked HarnessInjected for OpenAI tool-turn folding")
	}
	if !sawBlocked {
		t.Fatal("DisabledTools(Bash) must still be blocked at runtime during settlement")
	}
}

// F405: When harness.Query runs with compaction.Compactor + ProviderSummarizer,
// AutoCompact must fork the session's exact System, DynamicBoundary, Tools, and
// leading SystemReminder into the summarization request.
func TestF405HarnessForksParentPrefixIntoAutoCompact(t *testing.T) {
	var sumReqs []llm.CompletionRequest
	sumProv := &f405SummaryProvider{onReq: func(req llm.CompletionRequest) {
		sumReqs = append(sumReqs, req)
	}}
	comp := compaction.New(compaction.Config{
		ContextWindow:   200000,
		MaxOutputTokens: 8000,
		KeepRecent:      2,
	}, compaction.ProviderSummarizer(sumProv, 8000, true))

	m := &scriptedModel{turns: [][]llm.StreamEvent{
		usageToolTurn("c1", "Bash", `{"command":"echo 1"}`, 190000, 100), // reports 190100 > autoThreshold(179000)
		usageTextTurn("done", 2000, 50),
	}}
	sys := []string{"STATIC_SYSTEM_PROMPT", "DYNAMIC_SEGMENT"}
	reminder := "<system-reminder>\nToday's date is 2026-12-14.\n</system-reminder>"
	in := QueryInput{
		System:          sys,
		DynamicBoundary: 1,
		SystemReminder:  reminder,
		Messages: []llm.Message{
			llm.UserText("u1"),
			{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("a1")}},
			llm.UserText("u2"),
			{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("a2")}},
			llm.UserText("u3"),
		},
		Tools:          tool.NewRegistry(tool.NewBash(), tool.NewRead()),
		PermissionMode: permission.ModeBypass,
		WorkingDir:     t.TempDir(),
		Compactor:      comp,
	}
	term := drain(t, in, QueryDeps{CallModel: m.call})
	if term.Reason != ReasonCompleted {
		t.Fatalf("reason=%v, want ReasonCompleted", term.Reason)
	}
	if len(sumReqs) != 1 {
		t.Fatalf("expected 1 AutoCompact summarizer call, got %d", len(sumReqs))
	}
	sr := sumReqs[0]
	if len(sr.System) != 2 || sr.System[0] != sys[0] || sr.System[1] != sys[1] {
		t.Fatalf("summarizer System=%v, want %v", sr.System, sys)
	}
	if sr.DynamicBoundary != 1 {
		t.Fatalf("summarizer DynamicBoundary=%d, want 1", sr.DynamicBoundary)
	}
	if len(sr.Tools) != 2 || sr.Tools[0].Name != "Bash" || sr.Tools[1].Name != "Read" {
		t.Fatalf("summarizer Tools=%+v, want [Bash Read]", sr.Tools)
	}
	if len(sr.Messages) == 0 || sr.Messages[0].Text() != reminder {
		t.Fatalf("summarizer missing leading SystemReminder: %+v", sr.Messages)
	}
}

type f405SummaryProvider struct {
	onReq func(llm.CompletionRequest)
}

func (p *f405SummaryProvider) Stream(_ context.Context, req llm.CompletionRequest) iter.Seq2[llm.StreamEvent, error] {
	p.onReq(req)
	return func(yield func(llm.StreamEvent, error) bool) {
		yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "<summary>ok</summary>"}, nil)
		yield(llm.StreamEvent{Type: llm.SEMessageStop}, nil)
	}
}

func (p *f405SummaryProvider) Complete(_ context.Context, req llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
	p.onReq(req)
	return llm.Message{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("<summary>ok</summary>")}}, "end_turn", llm.Usage{}, nil
}
