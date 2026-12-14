package agent

import (
	"encoding/json"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// seedLongWorker reproduces the shape that made the defect observable: an early
// 'result' the worker later superseded, then a long run of tool steps (each one a
// real activity row), then the terminal 'result' carrying the conclusion.
//
// The filler is inserted as ONE generate_series statement rather than 1100
// AppendActivity calls. Behaviour is identical — the rows are the same rows in the
// same id order — but a single statement is two orders of magnitude faster and
// holds no long transaction, so the fixture does not deadlock (SQLSTATE 40P01)
// against the schema/DDL work other packages run concurrently on the same test
// database.
func seedLongWorker(t *testing.T, d *db.DB, ts *db.ExplorationStore, node int64, oldText, newText string) {
	t.Helper()
	retryDeadlock(t, "seed old result", func() error {
		_, err := ts.AppendActivity(db.Activity{NodeID: &node, Kind: "result", Summary: oldText, Detail: oldText})
		return err
	})
	retryDeadlock(t, "seed filler activity", func() error {
		_, err := d.Exec(`INSERT INTO activity(exploration_id, node_id, kind, tool, summary, detail, metadata)
SELECT $1, $2, 'tool_result', 'Bash', 'step', 'body', '{}' FROM generate_series(1, 1100)`, ts.ID(), node)
		return err
	})
	retryDeadlock(t, "seed new result", func() error {
		_, err := ts.AppendActivity(db.Activity{NodeID: &node, Kind: "result", Summary: newText, Detail: newText})
		return err
	})
}

// retryDeadlock reruns one statement a few times when postgres reports 40P01.
//
// The agent suite serializes itself against other packages with an advisory lock,
// but when another package already holds it the lock wait ends in the server's
// statement timeout and TestMain continues UNSERIALIZED. In that window this
// fixture's writes can deadlock against the other package's schema work. Each
// attempted statement is atomic on its own (autocommit), so a retry cannot leave a
// half-written fixture; anything that is not a deadlock/lock timeout fails at once.
func retryDeadlock(t *testing.T, what string, fn func() error) {
	t.Helper()
	var err error
	for attempt := 0; attempt < 6; attempt++ {
		if err = fn(); err == nil {
			return
		}
		msg := err.Error()
		if !strings.Contains(msg, "40P01") && !strings.Contains(msg, "deadlock") &&
			!strings.Contains(msg, "55P03") && !strings.Contains(msg, "57014") {
			break
		}
		time.Sleep(time.Duration(attempt+1) * 250 * time.Millisecond)
	}
	t.Fatalf("%s: %v", what, err)
}

// TestF40GetWorkerOutputPicksNewestResult pins the get_worker_output half of the
// defect P15 fixed in planner.go's workerOutput: ActivityList is ORDER BY id ASC,
// so asking for 1000 rows returns the OLDEST 1000. A long-running work (more than
// 1000 activity rows — the bulk HTTP/Bash steps push the terminal row out of the
// window) therefore never showed its final 'result'; the tool answered with an
// early stale 'text' or "（该 work 尚无任何输出）". The fix reads the TAIL
// (ActivityPageWithSources → ORDER BY id DESC). Before the fix summary/final_text
// were "OLD result".
func TestF40GetWorkerOutputPicksNewestResult(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { d.Close() }) // LIFO: closes after the row cleanups below

	task, err := d.CreateTaskWithOptions("f40 get_worker_output tail", "tail query", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	ts := d.Exploration(task.ExplorationID)

	intent, err := ts.AddNode(db.KindIntent, map[string]any{"summary": "long worker"}, 0, "done", "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	seedLongWorker(t, d, ts, intent, "OLD result", "NEW result")

	tools := NewToolSet(ts, "planner")
	got := callReadJSON(t, tools.getWorkerOutput(), `{"intent_id":`+itoa(intent)+`}`)
	m, ok := got.(map[string]any)
	if !ok {
		t.Fatalf("get_worker_output result shape: %#v", got)
	}
	if m["final_text"] != "NEW result" {
		t.Fatalf("final_text=%v, want the newest result %q (oldest-1000 window bug)", m["final_text"], "NEW result")
	}
	if m["summary"] != "NEW result" {
		t.Fatalf("summary=%v, want %q — the OLD result was picked", m["summary"], "NEW result")
	}
	if inh, _ := m["inherited"].(bool); inh {
		t.Fatalf("local intent must not be marked inherited: %#v", m)
	}
}

// TestF40GetWorkerOutputInheritedPicksNewestResult covers the source-aware branch
// the local test cannot reach: for an intent owned by a linked source task,
// get_worker_output reads through ActivityPageForTerminalIntent — a separate query
// with its own terminal-state and row-kind filters. It is a tail read too, and the
// inherited marking must survive the new path: if ActivityPageWithSources picked
// the wrong owner the tool would answer "（该 work 尚无任何输出）" instead.
func TestF40GetWorkerOutputInheritedPicksNewestResult(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { d.Close() })

	source, err := d.CreateTaskWithOptions("f40 source", "source goal", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(source.ID) })
	srcStore := d.Exploration(source.ExplorationID)

	intent, err := srcStore.AddNode(db.KindIntent, map[string]any{"summary": "source worker"}, 0, "done", "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	seedLongWorker(t, d, srcStore, intent, "OLD inherited", "NEW inherited")

	owner, err := d.CreateTaskWithOptions("f40 owner", "owner goal", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(owner.ID) })
	linkSourceTask(t, d, owner.ID, source.ID)

	tools := NewToolSet(d.Exploration(owner.ExplorationID), "planner")
	got := callReadJSON(t, tools.getWorkerOutput(), `{"intent_id":`+itoa(intent)+`}`)
	m, ok := got.(map[string]any)
	if !ok {
		t.Fatalf("inherited get_worker_output result shape: %#v", got)
	}
	if m["final_text"] != "NEW inherited" {
		t.Fatalf("inherited final_text=%v, want %q", m["final_text"], "NEW inherited")
	}
	if inh, _ := m["inherited"].(bool); !inh {
		t.Fatalf("source-task intent must be marked inherited: %#v", m)
	}
	if sid, _ := m["source_task_id"].(float64); int64(sid) != source.ID {
		t.Fatalf("source_task_id=%v, want %d: %#v", m["source_task_id"], source.ID, m)
	}
}

// itoa avoids importing strconv in a test file that otherwise needs nothing from it.
func itoa(v int64) string {
	b, _ := json.Marshal(v)
	return string(b)
}

// linkSourceTask records a source-task relation directly.
//
// CreateTaskWithOptions(SourceTaskIDs:) cannot be used here: it wraps the whole
// create in one transaction, and that transaction deadlocks (SQLSTATE 40P01)
// against the schema/DDL work other packages run concurrently on the same test
// database. The relation is a single row, and it is all the inherited
// get_worker_output path actually reads (DirectSourceStores), so writing it
// standalone with a bounded retry is both simpler and immune to the contention.
func linkSourceTask(t *testing.T, d *db.DB, taskID, sourceID int64) {
	t.Helper()
	retryDeadlock(t, "link source task", func() error {
		_, err := d.Exec(`INSERT INTO task_relations(task_id, source_task_id) VALUES ($1,$2)`, taskID, sourceID)
		return err
	})
}
