package agent

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
)

// mkColdPair creates a settled intent + two yielded facts (a cold 2-node block).
func mkColdPair(t *testing.T, ts *db.ExplorationStore, tag string) (intent int64, facts []int64) {
	t.Helper()
	intent, err := ts.AddNode(db.KindIntent, map[string]any{"summary": "intent " + tag}, 0, "done", "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	for _, n := range []string{"a", "b"} {
		f, err := ts.AddNode(db.KindFact, map[string]any{"summary": "fact " + tag + "-" + n}, 0, "confirmed", "test", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := ts.Link(intent, db.RelYields, f); err != nil {
			t.Fatal(err)
		}
		facts = append(facts, f)
	}
	return intent, facts
}

// TestP15FoldBlockFoldsColdBlockAndDropsRevivedMember pins both halves of the
// cold-digest commit invariant at the call site that used to reload the whole
// graph per block: a genuinely cold block is folded, and a member that revived
// (its intent reopened) between grouping and commit is dropped.
func TestP15FoldBlockFoldsColdBlockAndDropsRevivedMember(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		f178DBUnavailable(t, err)
	}
	d, err := db.Open(dsn)
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _ = d.Close() })
	task, err := d.CreateTaskWithOptions("p15 fold invariant", "fold invariant", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	ts := d.Exploration(task.ExplorationID)

	prov := captureUsageProvider{stream: func(_ context.Context, yield func(llm.StreamEvent, error) bool) {
		if !yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "digest body"}, nil) {
			return
		}
		yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "end_turn"}, nil)
	}}
	c := NewCompactor(prov, "test-model")

	// --- case 1: a stale-cold block folds.
	iA, fA := mkColdPair(t, ts, "A")
	g, nodeByID, err := loadColdGraph(ts)
	if err != nil {
		t.Fatal(err)
	}
	cvers, err := ts.ContentVersions()
	if err != nil {
		t.Fatal(err)
	}
	hot := g.hotSet()
	if hot[fA[0]] || hot[fA[1]] {
		t.Fatalf("facts behind a settled intent must be cold: %v", hot)
	}
	b := block{Members: []int64{fA[0], fA[1]}, Anchors: []int64{iA}}
	if stop := c.foldBlock(context.Background(), ts, g, b, nodeByID, cvers, 1, hot); stop {
		t.Fatal("foldBlock asked to stop on a healthy fold")
	}
	covered, err := ts.CoveredMembers()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := covered[fA[0]]; !ok {
		t.Fatalf("cold block was not folded: covered=%v", covered)
	}
	if _, ok := covered[fA[1]]; !ok {
		t.Fatalf("cold block was not folded: covered=%v", covered)
	}
	digests, err := ts.ActiveDigests()
	if err != nil {
		t.Fatal(err)
	}
	if len(digests) != 1 {
		t.Fatalf("active digests=%d, want 1", len(digests))
	}
	var payload struct {
		Signature string `json:"signature"`
	}
	if err := json.Unmarshal(digests[0].Payload, &payload); err != nil {
		t.Fatal(err)
	}
	if want := blockSignature(block{Members: []int64{fA[0], fA[1]}, Anchors: []int64{iA}}, cvers); payload.Signature != want {
		t.Fatalf("digest signature=%q, want the block signature %q", payload.Signature, want)
	}

	// --- case 2: a member revived during compress must NOT be covered.
	iB, fB := mkColdPair(t, ts, "B")
	g2, nodeByID2, err := loadColdGraph(ts)
	if err != nil {
		t.Fatal(err)
	}
	cvers2, err := ts.ContentVersions()
	if err != nil {
		t.Fatal(err)
	}
	staleHot := g2.hotSet() // round-start snapshot: B is still settled here
	if staleHot[fB[0]] {
		t.Fatal("precondition: fact must be cold before the reopen")
	}
	// The revival happens while the body is being generated.
	if err := ts.SetIntentState(iB, "open"); err != nil {
		t.Fatal(err)
	}
	before, err := ts.ActiveDigests()
	if err != nil {
		t.Fatal(err)
	}
	if stop := c.foldBlock(context.Background(), ts, g2, block{Members: []int64{fB[0], fB[1]}, Anchors: []int64{iB}}, nodeByID2, cvers2, 1, staleHot); stop {
		t.Fatal("foldBlock asked to stop without a supersede failure")
	}
	after, err := ts.CoveredMembers()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := after[fB[0]]; ok {
		t.Fatal("INVARIANT BROKEN: a revived member got folded")
	}
	if _, ok := after[fB[1]]; ok {
		t.Fatal("INVARIANT BROKEN: a revived member got folded")
	}
	nowDigests, err := ts.ActiveDigests()
	if err != nil {
		t.Fatal(err)
	}
	if len(nowDigests) != len(before) {
		t.Fatalf("revived block still produced a digest: %d -> %d", len(before), len(nowDigests))
	}
}
