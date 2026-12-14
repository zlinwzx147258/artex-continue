package agent

import (
	"context"
	"testing"
)

// F38: agent/chat.go used to rebuild the RunInfo field by field
// (RunInfo{TaskID: ..., SessionID: ...}), which silently dropped ExplorationID and
// IntentID carried in by the caller. chatRunInfo must INHERIT the whole outer
// RunInfo and override only SessionID — otherwise a task-scoped conversation run
// (P3 trigger queue) or a worker-hosted chat loses attribution side consumers
// depend on (sidequestion.Parent takes ExplorationID/IntentID from here).
func TestChatRunInfoInheritsOuterAttribution(t *testing.T) {
	outer := RunInfo{TaskID: 7, ExplorationID: 11, IntentID: 13, SessionID: "old-session"}
	got := chatRunInfo(WithRunInfo(context.Background(), outer), "conv-42")
	want := RunInfo{TaskID: 7, ExplorationID: 11, IntentID: 13, SessionID: "conv-42"}
	if got != want {
		t.Fatalf("chatRunInfo = %+v, want %+v", got, want)
	}
}

// A plain platform chat turn arrives with no outer RunInfo: every inherited field
// must stay zero (TaskID 0 is what the attribution guards key off) while the
// session id is still stamped.
func TestChatRunInfoWithoutOuterAttribution(t *testing.T) {
	got := chatRunInfo(context.Background(), "conv-9")
	want := RunInfo{SessionID: "conv-9"}
	if got != want {
		t.Fatalf("chatRunInfo = %+v, want %+v", got, want)
	}
}
