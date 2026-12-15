package compaction

import (
	"context"
	"strings"
	"testing"

	"github.com/Autumn-27/norma/llm"
)

func TestF409AutoCompactPreservesPinnedContextVerbatim(t *testing.T) {
	mandate := "本次意图专属工作目录：/data/tasks/19/i42\n意图 id: 42"
	c := New(Config{
		ContextWindow: 64000,
		KeepRecent:    2,
		PinnedContext: mandate,
	}, func(_ context.Context, _ []llm.Message) (string, error) {
		return "Summary:\nWorker checked endpoint A.", nil
	})

	msgs := []llm.Message{
		llm.UserText("initial overview"),
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("step 1")}},
		llm.UserText("step 2"),
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("step 3")}},
		llm.UserText("recent user"),
		{Role: llm.RoleAssistant, Content: []llm.ContentBlock{llm.TextBlock("recent assistant")}},
	}

	out, changed := c.autoCompact(context.Background(), msgs, 60000, "auto")
	if !changed {
		t.Fatal("expected autoCompact to compact messages")
	}
	apiView := llm.MessagesForAPI(out)
	if len(apiView) == 0 {
		t.Fatal("empty post-compaction API view")
	}
	summaryText := apiView[0].Text()
	if !strings.Contains(summaryText, "Worker checked endpoint A.") {
		t.Fatalf("summary missing prose digest: %q", summaryText)
	}
	if !strings.Contains(summaryText, mandate) {
		t.Fatalf("summary dropped PinnedContext:\n%s", summaryText)
	}
}
