package agent

import (
	"testing"

	"github.com/Autumn-27/artex/db"
)

// TestF60WorkerOutputFallsBackToNewestText pins the second half of the P15 tail-read
// fix. The tail window is right, but the "sticky" fallback (`text` only when no
// result had been seen yet) still picked the OLDEST text in the window: a work whose
// newest activity is narrative text was reported to the planner as having concluded
// with its very first line, and renderTriggers feeds that straight into the wake-up
// prompt as "该 work 的结论". The fallback must be the newest text.
func TestF60WorkerOutputFallsBackToNewestText(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		f178DBUnavailable(t, err)
	}
	d, err := db.Open(dsn)
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _ = d.Close() })
	task, err := d.CreateTaskWithOptions("f60 workerOutput text tail", "tail text", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	ts := d.Exploration(task.ExplorationID)

	intent, err := ts.AddNode(db.KindIntent, map[string]any{"summary": "text-only worker"}, 0, "done", "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	node := intent
	// No 'result' row at all, so the fallback is what decides the answer. Several
	// text rows are interleaved with tool results, as in a real long run.
	for _, s := range []string{"FIRST narration", "middle narration", "NEWEST narration"} {
		if _, err := ts.AppendActivity(db.Activity{NodeID: &node, Kind: "text", Summary: s, Detail: s}); err != nil {
			t.Fatal(err)
		}
		for i := 0; i < 3; i++ {
			if _, err := ts.AppendActivity(db.Activity{NodeID: &node, Kind: "tool_result", Tool: "Bash", Summary: "step", Detail: "body"}); err != nil {
				t.Fatal(err)
			}
		}
	}

	if got, want := workerOutput(ts, intent), "NEWEST narration"; got != want {
		t.Fatalf("workerOutput=%q, want the newest text %q (sticky-first-text bug)", got, want)
	}
}
