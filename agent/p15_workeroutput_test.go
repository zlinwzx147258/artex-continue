package agent

import (
	"testing"

	"github.com/Autumn-27/artex/db"
)

// TestP15WorkerOutputPicksNewestResult proves defect 6 is a bug, not by design:
// workerOutput picks the LAST 'result' activity. ActivityList is ORDER BY id ASC,
// so before the fix the 1000-row window was the OLDEST 1000 — for a worker with
// more than 1000 activity rows the newest result (the conclusion the planner shows
// for a finished intent) was never seen.
func TestP15WorkerOutputPicksNewestResult(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		f178DBUnavailable(t, err)
	}
	d, err := db.Open(dsn)
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _ = d.Close() })
	task, err := d.CreateTaskWithOptions("p15 workerOutput tail", "tail query", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	ts := d.Exploration(task.ExplorationID)

	intent, err := ts.AddNode(db.KindIntent, map[string]any{"summary": "long worker"}, 0, "done", "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	node := intent
	// An old conclusion the worker later superseded, then >1000 tool_result rows
	// (the HTTP-response-shaped bulk that pushes the terminal row out of the
	// oldest-1000 window), then the real final conclusion.
	if _, err := ts.AppendActivity(db.Activity{NodeID: &node, Kind: "result", Summary: "OLD result", Detail: "OLD result"}); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 1100; i++ {
		if _, err := ts.AppendActivity(db.Activity{NodeID: &node, Kind: "tool_result", Tool: "Bash", Summary: "step", Detail: "body"}); err != nil {
			t.Fatal(err)
		}
	}
	if _, err := ts.AppendActivity(db.Activity{NodeID: &node, Kind: "result", Summary: "NEW result", Detail: "NEW result"}); err != nil {
		t.Fatal(err)
	}

	got := workerOutput(ts, intent)
	if got != "NEW result" {
		t.Fatalf("workerOutput=%q, want the newest result %q (oldest-1000 window bug)", got, "NEW result")
	}
}
