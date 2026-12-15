package sidequestion

import (
	"context"
	"encoding/json"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/harness"
	"github.com/Autumn-27/norma/llm"
)

func TestF405FinishPreservesNoaProjectedSnapshot(t *testing.T) {
	t.Run("structural_noa_ref_tag_detection", func(t *testing.T) {
		var snapshots []Snapshot
		p := Bind(fakeProvider{complete: func(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
			return assistant("projected final answer"), "end_turn", llm.Usage{}, nil
		}}, Model{Model: "deepseek-reasoner"})

		ctx, deps := Attach(WithPublisher(t.Context(), func(s Snapshot) {
			snapshots = append(snapshots, s)
		}), Parent{ConversationID: 77}, harness.QueryDeps{}, p)

		projectedReq := llm.CompletionRequest{
			System: []string{"system"},
			Messages: []llm.Message{
				llm.UserText("<system-reminder>date</system-reminder>"),
				llm.UserText("original request\n<noa-ref id=\"m00001\" tokens=\"120\"/>"),
				llm.UserText("[Compressed turns 1..4 summary]"),
			},
		}
		if _, _, _, err := deps.CallModelSync(ctx, projectedReq); err != nil {
			t.Fatal(err)
		}
		beforeFinishCount := len(snapshots)
		beforeFinishJSON := string(mustJSON(t, snapshots[len(snapshots)-1].Request.Messages))

		// Finish receives raw un-projected Terminal.Messages (much longer, no ref tags).
		rawTerminal := []llm.Message{
			llm.UserText("original request"),
			assistant("turn 1"),
			llm.UserText("turn 2 raw"),
			assistant("turn 3"),
			llm.UserText("turn 4 raw"),
			assistant("projected final answer"),
		}
		Finish(ctx, rawTerminal)

		if len(snapshots) != beforeFinishCount {
			t.Fatalf("Finish overwrote projected snapshot (snapshots grew %d -> %d)", beforeFinishCount, len(snapshots))
		}
		afterFinishJSON := string(mustJSON(t, snapshots[len(snapshots)-1].Request.Messages))
		if afterFinishJSON != beforeFinishJSON {
			t.Fatalf("projected snapshot mutated on Finish:\nbefore=%s\nafter=%s", beforeFinishJSON, afterFinishJSON)
		}
		if !strings.Contains(snapshots[len(snapshots)-1].Request.Messages[1].Text(), `<noa-ref id="m00001"`) {
			t.Fatalf("projected snapshot lost noa-ref tag: %q", snapshots[len(snapshots)-1].Request.Messages[1].Text())
		}
	})

	t.Run("explicit_MarkProjected_preserves_even_without_tags", func(t *testing.T) {
		var snapshots []Snapshot
		p := Bind(fakeProvider{complete: func(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
			return assistant("done"), "end_turn", llm.Usage{}, nil
		}}, Model{Model: "deepseek-chat"})

		ctx, deps := Attach(WithPublisher(t.Context(), func(s Snapshot) {
			snapshots = append(snapshots, s)
		}), Parent{ConversationID: 78}, harness.QueryDeps{}, p)
		MarkProjected(ctx)

		projectedReq := llm.CompletionRequest{
			System: []string{"system"},
			Messages: []llm.Message{
				llm.UserText("<system-reminder>date</system-reminder>"),
				llm.UserText("projected summary"),
			},
		}
		if _, _, _, err := deps.CallModelSync(ctx, projectedReq); err != nil {
			t.Fatal(err)
		}
		beforeCount := len(snapshots)
		Finish(ctx, []llm.Message{llm.UserText("raw turn 1"), assistant("raw turn 2"), assistant("done")})
		if len(snapshots) != beforeCount {
			t.Fatalf("MarkProjected snapshot was overwritten by Finish (count %d -> %d)", beforeCount, len(snapshots))
		}
	})

	t.Run("projected_appends_only_trailing_tool_result", func(t *testing.T) {
		var snapshots []Snapshot
		p := Bind(fakeProvider{complete: func(context.Context, llm.CompletionRequest) (llm.Message, string, llm.Usage, error) {
			return llm.Message{
				Role: llm.RoleAssistant,
				Content: []llm.ContentBlock{{
					Type:  llm.BlockToolUse,
					ID:    "tool-99",
					Name:  "read",
					Input: json.RawMessage(`{"path":"a.txt"}`),
				}},
			}, "tool_use", llm.Usage{}, nil
		}}, Model{Model: "deepseek-reasoner"})

		ctx, deps := Attach(WithPublisher(t.Context(), func(s Snapshot) {
			snapshots = append(snapshots, s)
		}), Parent{ConversationID: 79}, harness.QueryDeps{}, p)
		MarkProjected(ctx)

		projectedReq := llm.CompletionRequest{
			System: []string{"system"},
			Messages: []llm.Message{
				llm.UserText("<system-reminder>date</system-reminder>"),
				llm.UserText("task prompt\n<noa-ref id=\"m00001\" tokens=\"50\"/>"),
			},
		}
		if _, _, _, err := deps.CallModelSync(ctx, projectedReq); err != nil {
			t.Fatal(err)
		}
		prefixBefore := string(mustJSON(t, snapshots[len(snapshots)-1].Request.Messages))

		rawTerminal := []llm.Message{
			llm.UserText("task prompt"),
			{
				Role: llm.RoleAssistant,
				Content: []llm.ContentBlock{{
					Type:  llm.BlockToolUse,
					ID:    "tool-99",
					Name:  "read",
					Input: json.RawMessage(`{"path":"a.txt"}`),
				}},
			},
			{
				Role:    llm.RoleUser,
				Content: []llm.ContentBlock{llm.ToolResultText("tool-99", "file contents", false)},
			},
		}
		Finish(ctx, rawTerminal)

		last := snapshots[len(snapshots)-1].Request.Messages
		if len(last) != 4 {
			t.Fatalf("expected projected prefix (2) + completed tool exchange (2) = 4 messages, got %d", len(last))
		}
		prefixAfter := string(mustJSON(t, last[:2]))
		if prefixAfter != prefixBefore {
			t.Fatalf("projected prefix mutated when appending trailing tool exchange:\nbefore=%s\nafter=%s", prefixBefore, prefixAfter)
		}
		if len(last[2].ToolUses()) != 1 || last[2].ToolUses()[0].ID != "tool-99" {
			t.Fatalf("trailing tool_use missing: %+v", last[2])
		}
		if !strings.Contains(string(mustJSON(t, last[3])), "file contents") {
			t.Fatalf("trailing tool result missing: %+v", last[3])
		}
	})
}
