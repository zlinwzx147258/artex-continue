package agent

// F208: loadColdGraph pulled the full JSONB payload for every node of the
// exploration to build a graph that only needs ID/Kind/State. Production
// measured 2,497 B/row for the full row vs 24 B/row for those three columns
// (104×), with payload/TOAST decompression accounting for 75.7 of the 80.6 ms
// query. The fix pulls the lite projection instead (db.NodesLite) and hydrates
// payloads only for the ids a compression block actually renders.
//
// These tests pin the two properties the fix depends on:
//   - the graph built from lite nodes is byte-for-byte the same graph, and
//   - the compression prompt is unchanged, because the payload-dependent path
//     hydrates the block's members/anchors before building it.

import (
	"context"
	"fmt"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// f208Fixture builds a small but structurally meaningful exploration:
//
//	origin fact → done intent → 2 facts (a cold, foldable block)
//	           → open intent (live → keeps its ancestors hot)
//
// so both the cold and hot paths of the graph algorithms are exercised.
func f208Fixture(t *testing.T) (*db.DB, *db.ExplorationStore, int64, []int64, int64) {
	t.Helper()
	dsn, _, err := db.DSN()
	if err != nil {
		f178DBUnavailable(t, err)
	}
	d, err := db.Open(dsn)
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _ = d.Close() })
	task, err := d.CreateTaskWithOptions("f208 nodeslite", "f208", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	ts := d.Exploration(task.ExplorationID)

	// Origin fact (created by CreateTaskWithOptions) is the root.
	doneIntent, err := ts.AddNode(db.KindIntent, map[string]any{"summary": "settled intent"}, 0, "done", "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	liveIntent, err := ts.AddNode(db.KindIntent, map[string]any{"summary": "live intent"}, 0, "open", "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	var facts []int64
	for _, body := range []struct{ summary, conf string }{
		{"fact alpha", "verified"},
		{"fact beta", "unverified"},
	} {
		f, err := ts.AddNode(db.KindFact, map[string]any{"summary": body.summary, "confidence": body.conf}, 0, "confirmed", "test", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := ts.Link(doneIntent, db.RelYields, f); err != nil {
			t.Fatal(err)
		}
		facts = append(facts, f)
	}
	return d, ts, doneIntent, facts, liveIntent
}

// TestF208LoadColdGraphUsesLiteProjection is the RED/GREEN core: the same graph
// must come out of loadColdGraph whether the caller would have selected the full
// rows or the lite projection. It compares against an independently built graph
// from the FULL nodes, so a wrong projection (e.g. state silently zeroed) fails.
func TestF208LoadColdGraphUsesLiteProjection(t *testing.T) {
	_, ts, doneIntent, facts, liveIntent := f208Fixture(t)

	g, byID, err := loadColdGraph(ts)
	if err != nil {
		t.Fatal(err)
	}
	const allRows = 1 << 30
	full, err := ts.Nodes(allRows) // the pre-F208 query
	if err != nil {
		t.Fatal(err)
	}
	edges, err := ts.Edges(allRows)
	if err != nil {
		t.Fatal(err)
	}

	// Rebuild the reference graph exactly the way the old code did.
	cgN := make([]cgNode, 0, len(full))
	for _, n := range full {
		cgN = append(cgN, cgNode{ID: n.ID, Kind: n.Kind, State: n.State})
	}
	cgE := make([]cgEdge, 0, len(edges))
	for _, e := range edges {
		cgE = append(cgE, cgEdge{From: e.From, Rel: e.Rel, To: e.To})
	}
	want := newColdGraph(cgN, cgE)

	// 1. Node set + attributes must be identical.
	if len(g.nodes) != len(want.nodes) {
		t.Fatalf("node count differs: lite=%d full=%d", len(g.nodes), len(want.nodes))
	}
	for id, wn := range want.nodes {
		gn, ok := g.nodes[id]
		if !ok {
			t.Fatalf("lite graph is missing node %d", id)
		}
		if gn != wn {
			t.Fatalf("node %d differs: lite=%+v full=%+v", id, gn, wn)
		}
	}
	// 2. Topology must be identical (parents/children adjacency).
	if len(g.parents) != len(want.parents) || len(g.children) != len(want.children) {
		t.Fatalf("adjacency size differs: parents %d/%d children %d/%d",
			len(g.parents), len(want.parents), len(g.children), len(want.children))
	}
	for id, wp := range want.parents {
		gp := g.parents[id]
		if strings.TrimSpace(strings.Join(f208IDs(wp), ",")) != strings.TrimSpace(strings.Join(f208IDs(gp), ",")) {
			t.Fatalf("parents of %d differ: lite=%v full=%v", id, gp, wp)
		}
	}
	// 3. The derived sets the compaction actually consumes must match.
	for name, fn := range map[string]func(*coldGraph) map[int64]bool{
		"hot":            func(c *coldGraph) map[int64]bool { return c.hotSet() },
		"structuralCold": func(c *coldGraph) map[int64]bool { return c.structuralCold(c.hotSet()) },
	} {
		a, b := fn(g), fn(want)
		if len(a) != len(b) {
			t.Fatalf("%s size differs: lite=%d full=%d", name, len(a), len(b))
		}
		for id := range b {
			if !a[id] {
				t.Fatalf("%s: lite graph lost node %d", name, id)
			}
		}
	}
	// 4. Block grouping (the fold decision) must match.
	p := defaultColdParams()
	gb := g.group(g.eligibleCold(g.structuralCold(g.hotSet()), map[int64]*int64{}, 100, p), p)
	wb := want.group(want.eligibleCold(want.structuralCold(want.hotSet()), map[int64]*int64{}, 100, p), p)
	if len(gb) != len(wb) {
		t.Fatalf("block count differs: lite=%d full=%d", len(gb), len(wb))
	}
	for i := range wb {
		if strings.Join(f208IDs(gb[i].Members), ",") != strings.Join(f208IDs(wb[i].Members), ",") {
			t.Fatalf("block %d members differ: lite=%v full=%v", i, gb[i].Members, wb[i].Members)
		}
		if strings.Join(f208IDs(gb[i].Anchors), ",") != strings.Join(f208IDs(wb[i].Anchors), ",") {
			t.Fatalf("block %d anchors differ: lite=%v full=%v", i, gb[i].Anchors, wb[i].Anchors)
		}
	}

	// 5. The lite index must hold the right Kind/State (digestPayload reads Kind
	//    from it) but no payload until hydrated.
	if n := byID[liveIntent]; n == nil || n.Kind != db.KindIntent || n.State != "open" {
		t.Fatalf("byID lost live intent attributes: %+v", n)
	}
	if n := byID[facts[0]]; n == nil || n.Kind != db.KindFact || n.State != "confirmed" {
		t.Fatalf("byID lost fact attributes: %+v", n)
	}
	if len(byID[facts[0]].Payload) != 0 {
		t.Fatal("loadColdGraph must not fetch payloads (that is the F208 waste)")
	}

	// 6. Hydration restores payload for exactly the asked ids.
	if err := hydrateNodePayloads(ts, byID, []int64{facts[0], doneIntent}); err != nil {
		t.Fatal(err)
	}
	if len(byID[facts[0]].Payload) == 0 {
		t.Fatal("hydration did not restore the member payload")
	}
	if len(byID[liveIntent].Payload) != 0 {
		t.Fatal("hydration must not fetch ids it was not asked for")
	}
}

// TestF208CompressionPromptUnchanged pins the property that made the naive fix
// (drop payload entirely) wrong: buildCompressionInput needs each member's
// summary/confidence and each anchor's summary, so after hydration the prompt
// must be identical to one built from fully-loaded nodes.
func TestF208CompressionPromptUnchanged(t *testing.T) {
	_, ts, doneIntent, facts, liveIntent := f208Fixture(t)

	g, byID, err := loadColdGraph(ts)
	if err != nil {
		t.Fatal(err)
	}
	b := block{Members: []int64{facts[0], facts[1]}, Anchors: []int64{doneIntent}}

	// Without hydration the summaries would be empty — that is the trap.
	emptyPrompt := buildCompressionInput(g, b, byID)
	if strings.Contains(emptyPrompt, "fact alpha") {
		t.Fatal("un-hydrated prompt unexpectedly contains a summary; test premise broken")
	}

	if err := hydrateNodePayloads(ts, byID, append(append([]int64{}, b.Members...), b.Anchors...)); err != nil {
		t.Fatal(err)
	}
	got := buildCompressionInput(g, b, byID)

	// Reference: the pre-F208 world where loadColdGraph returned full nodes.
	const allRows = 1 << 30
	fullNodes, err := ts.Nodes(allRows)
	if err != nil {
		t.Fatal(err)
	}
	ref := map[int64]*db.Node{}
	for _, n := range fullNodes {
		ref[n.ID] = n
	}
	want := buildCompressionInput(g, b, ref)

	if got != want {
		t.Fatalf("compression prompt changed by F208:\n--- got ---\n%s\n--- want ---\n%s", got, want)
	}
	for _, must := range []string{"fact alpha", "fact beta", "confidence=verified", "settled intent"} {
		if !strings.Contains(got, must) {
			t.Fatalf("prompt lost %q:\n%s", must, got)
		}
	}
	// The live intent is outside this block; a hydrated anchor is the settled one.
	if ref[liveIntent] == nil {
		t.Fatal("fixture sanity: live intent must exist")
	}
}

// TestF208FoldBlockStillSendsMemberSummaries is the end-to-end guard for the
// trap the naive fix falls into: dropping the whole-graph payload is only safe
// because foldBlock hydrates the block's own ids before compressing. This test
// drives the REAL foldBlock path and inspects the prompt actually sent to the
// provider, so removing (or misplacing) the hydration fails here — not only in
// the unit-level helper test above.
func TestF208FoldBlockStillSendsMemberSummaries(t *testing.T) {
	silenceLog(t)
	dsn, _, err := db.DSN()
	if err != nil {
		f178DBUnavailable(t, err)
	}
	d, err := db.Open(dsn)
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _ = d.Close() })
	task, err := d.CreateTaskWithOptions("f208 foldblock", "f208", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	ts := d.Exploration(task.ExplorationID)

	// Same shape as mkColdPair: settled intent ← two yielded facts.
	intentID, facts := mkColdPair(t, ts, "F208")

	g, byID, err := loadColdGraph(ts)
	if err != nil {
		t.Fatal(err)
	}
	cvers, err := ts.ContentVersions()
	if err != nil {
		t.Fatal(err)
	}
	hot := g.hotSet()
	b := block{Members: []int64{facts[0], facts[1]}, Anchors: []int64{intentID}}

	prov := &countingProvider{}
	c := NewCompactor(prov, "test-model")
	if stop := c.foldBlock(context.Background(), ts, g, b, byID, cvers, 1, hot); stop {
		t.Fatal("foldBlock reported a commit failure, expected success")
	}
	if prov.n() != 1 {
		t.Fatalf("expected exactly one compression call, got %d", prov.n())
	}
	req := prov.calls[0]
	if len(req.Messages) == 0 {
		t.Fatal("no message in the compression request")
	}
	prompt := req.Messages[0].Text()
	// These strings live ONLY in the payloads, so they prove the members and the
	// anchor were hydrated before the prompt was rendered.
	for _, must := range []string{"fact F208-a", "fact F208-b", "intent F208"} {
		if !strings.Contains(prompt, must) {
			t.Fatalf("prompt sent to the model lost %q (payload not hydrated): %s", must, prompt)
		}
	}
}

// f208IDs renders ids for adjacency comparison.
func f208IDs(v []int64) []string {
	out := make([]string, len(v))
	for i, x := range v {
		out[i] = fmt.Sprintf("%d", x)
	}
	return out
}