package agent

import (
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/sidequestion"
	"github.com/Autumn-27/norma/transcript"
)

// TestF167TaskAttributedChatPublishesLegalParent reproduces R112 at its real
// construction site. The trigger queue runs a task-owned conversation through the
// chat path (server.runConversationSync stamps RunInfo{TaskID} and agent/chat.go
// keeps it while overriding SessionID), so attachSideCapture builds a parent with
// BOTH a conversation id and a task id — the shape the CHECK forbids.
//
// The in-memory Parent deliberately keeps both ids: the task attribution must stay
// visible to consumers (e.g. llmrec task tagging), so the reduction happens at the
// write boundary, where the row is built. What this test pins is that the boundary
// (Parent.RowParent, used by both Key and db.SaveSideSnapshot) yields a legal row
// and a key that names it.
//
// RED (before the fix): RowParent did not exist and the writer stored the raw
// parent, so every checkpoint of such a session violated the CHECK.
func TestF167TaskAttributedChatPublishesLegalParent(t *testing.T) {
	dir := t.TempDir()
	p := &sideAgentProvider{path: dir}
	bound := sidequestion.Bind(p, sidequestion.Model{Model: "fixture", Streaming: false})
	chat := NewChatAgent(bound, "reporter", dir, transcript.NewStore(dir), 100000)
	chat.SetNonStreaming(func() bool { return true })

	var snapshots []sidequestion.Snapshot
	ctx := sidequestion.WithPublisher(t.Context(), func(s sidequestion.Snapshot) {
		snapshots = append(snapshots, s)
	})
	// The task attribution the trigger queue adds for a task-owned fire.
	ctx = WithRunInfo(ctx, RunInfo{TaskID: 4242})
	if _, err := chat.Chat(ctx, "reporter", "conv-555001", "report the finding", 3, time.Minute, false, func(db.Activity) {}); err != nil {
		t.Fatal(err)
	}
	if len(snapshots) == 0 {
		t.Fatal("no checkpoint was published")
	}
	parent := snapshots[len(snapshots)-1].Parent
	// Precondition: this is the R112 shape (both identities are really present).
	if parent.ConversationID != 555001 || parent.TaskID != 4242 {
		t.Fatalf("fixture did not reproduce the R112 parent shape: %+v", parent)
	}
	// The row that would be written must satisfy the CHECK's exclusivity.
	row := parent.RowParent()
	if row.ConversationID <= 0 || row.TaskID != 0 || row.ExplorationID != 0 || row.IntentID != 0 {
		t.Fatalf("RowParent produced a row side_question_sessions_check would reject: %+v", row)
	}
	// And the key must name that row, so side questions resolve to it.
	if got, want := parent.Key(), "conv-555001"; got != want {
		t.Fatalf("Key()=%q, want %q", got, want)
	}
	if got := row.Key(); got != parent.Key() {
		t.Fatalf("key and written row disagree: raw=%q row=%q", parent.Key(), got)
	}
}
