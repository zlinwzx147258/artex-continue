package sidequestion

import "testing"

// TestF167KeyFollowsRowShape pins the R112 rule: a parent's key must name the row
// side_question_sessions_check will actually accept. A parent carrying BOTH a
// conversation id and a task id used to be keyed "conv-<id>" while the writer
// stored both columns, so every write violated the CHECK, the snapshot was
// re-queued forever, and the conversation's checkpoint was never persisted.
func TestF167KeyFollowsRowShape(t *testing.T) {
	cases := []struct {
		name   string
		parent Parent
		want   string
	}{
		// The legal conversation shape is unaffected (no behaviour change).
		{"conversation only", Parent{ConversationID: 7}, "conv-7"},
		// The legal task shapes are unaffected.
		{"task main", Parent{TaskID: 3, ExplorationID: 9}, "task-3-exp-9-main"},
		{"task worker", Parent{TaskID: 3, ExplorationID: 9, IntentID: 5}, "task-3-exp-9-worker-i5"},
		// The R112 shape: both identities. The conversation identity is the one the
		// HTTP routes address, and RowParent strips the task identity so the row can
		// be written at all.
		{"both identities", Parent{ConversationID: 7, TaskID: 3, ExplorationID: 9}, "conv-7"},
		{"both, worker", Parent{ConversationID: 7, TaskID: 3, ExplorationID: 9, IntentID: 5}, "conv-7"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			if got := tc.parent.Key(); got != tc.want {
				t.Errorf("Key()=%q, want %q", got, tc.want)
			}
			// The key must describe the normalised parent, and the normalised parent
			// must never carry both identities (that is what the CHECK forbids).
			row := tc.parent.RowParent()
			if row.ConversationID > 0 && row.TaskID > 0 {
				t.Errorf("RowParent kept conversation_id and task_id together: %+v", row)
			}
			if got := row.Key(); got != tc.want {
				t.Errorf("Key() of the normalised parent=%q, want %q (the key must name the written row)", got, tc.want)
			}
		})
	}
}
