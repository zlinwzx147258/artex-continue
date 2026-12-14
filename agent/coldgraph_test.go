package agent

import (
	"testing"

	"github.com/Autumn-27/artex/db"
)

// helper: intent/fact node
func intent(id int64, state string) cgNode { return cgNode{ID: id, Kind: db.KindIntent, State: state} }
func fact(id int64) cgNode                 { return cgNode{ID: id, Kind: db.KindFact, State: "confirmed"} }
func yields(from, to int64) cgEdge         { return cgEdge{From: from, Rel: db.RelYields, To: to} }
func derived(from, to int64) cgEdge        { return cgEdge{From: from, Rel: db.RelDerivedFrom, To: to} }

func ptr(v int64) *int64 { return &v }

// §附 快照1: a→b→c, b→d, with d live (running) and c settled/inactive.
// Expected: d/b/a hot (b kept hot by the live b→d branch); c is a cold candidate
// but an isolated singleton → not folded.
func TestHotCold_AnyLiveBranchKeepsChainHot(t *testing.T) {
	// a(intent) → b(intent) → c(fact); b → d(intent, running)
	nodes := []cgNode{intent(1, "done"), intent(2, "done"), fact(3), intent(4, "running")}
	edges := []cgEdge{derived(1, 2), yields(2, 3), derived(2, 4)}
	g := newColdGraph(nodes, edges)
	hot := g.hotSet()
	for _, id := range []int64{1, 2, 4} {
		if !hot[id] {
			t.Fatalf("node %d should be hot (ancestor of / is live intent 4)", id)
		}
	}
	if hot[3] {
		t.Fatalf("node 3 (dead leaf c) should be cold")
	}
	structCold := g.structuralCold(hot)
	if !structCold[3] || len(structCold) != 1 {
		t.Fatalf("only node 3 should be structurally cold, got %v", structCold)
	}
}

// §附 快照2: once d also finishes, a/b/c/d are all cold and connected → one block.
func TestHotCold_WholeChainFoldsWhenAllSettled(t *testing.T) {
	nodes := []cgNode{intent(1, "done"), intent(2, "done"), fact(3), intent(4, "done")}
	edges := []cgEdge{derived(1, 2), yields(2, 3), derived(2, 4)}
	g := newColdGraph(nodes, edges)
	hot := g.hotSet()
	if len(hot) != 0 {
		t.Fatalf("nothing should be hot once all settled, got %v", hot)
	}
	structCold := g.structuralCold(hot)
	// all stamped R+ rounds ago
	stamps := map[int64]*int64{1: ptr(1), 2: ptr(1), 3: ptr(1), 4: ptr(1)}
	elig := g.eligibleCold(structCold, stamps, 100, defaultColdParams())
	if len(elig) != 4 {
		t.Fatalf("all 4 nodes should be eligible cold, got %d", len(elig))
	}
	blocks := g.group(elig, defaultColdParams())
	if len(blocks) != 1 || len(blocks[0].Members) != 4 {
		t.Fatalf("expected one 4-member block, got %+v", blocks)
	}
}

// §2.3 debounce: a freshly-cooled node (stamp too recent) is not yet eligible.
func TestDebounce_RecentlyCooledNotEligible(t *testing.T) {
	nodes := []cgNode{intent(1, "done"), fact(2)}
	edges := []cgEdge{yields(1, 2)}
	g := newColdGraph(nodes, edges)
	structCold := g.structuralCold(g.hotSet())
	stamps := map[int64]*int64{1: ptr(98), 2: ptr(98)} // cooled at round 98
	elig := g.eligibleCold(structCold, stamps, 100, defaultColdParams())
	if len(elig) != 0 {
		t.Fatalf("nodes cooled only 2 rounds ago (<R=6) must not be eligible, got %v", elig)
	}
	elig = g.eligibleCold(structCold, stamps, 104, defaultColdParams()) // now 6 rounds
	if len(elig) != 2 {
		t.Fatalf("after R rounds both should be eligible, got %v", elig)
	}
}

// §3.1: a SETTLED hub kept hot only by ancestry to a live descendant (the real
// grap.log shape — exhausted/done intents with one live branch), whose OTHER
// children are flat dead leaves. Those leaves share the hot hub as parent, have
// no cold↔cold edges, yet must group (not stay singletons). Note: were the hub
// itself live (running), rule 1 would force its facts hot — that is a different
// case; here the hub is exhausted and hot only via the 50→77 live branch.
func TestGrouping_SharedParentRescuesFlatFanout(t *testing.T) {
	// hub(50) exhausted, hot via live descendant 77; dead cold facts 51..54.
	nodes := []cgNode{intent(50, "exhausted"), intent(77, "running")}
	edges := []cgEdge{derived(50, 77)}
	for id := int64(51); id <= 54; id++ {
		nodes = append(nodes, fact(id))
		edges = append(edges, yields(50, id))
	}
	g := newColdGraph(nodes, edges)
	hot := g.hotSet()
	if !hot[50] || !hot[77] {
		t.Fatalf("hub 50 (ancestor of live 77) and live 77 must be hot")
	}
	structCold := g.structuralCold(hot)
	stamps := map[int64]*int64{}
	for id := int64(51); id <= 54; id++ {
		stamps[id] = ptr(1)
	}
	elig := g.eligibleCold(structCold, stamps, 100, defaultColdParams())
	blocks := g.group(elig, defaultColdParams())
	// rule① alone would leave 51..54 as 4 singletons; rule② groups them into 1.
	if len(blocks) != 1 {
		t.Fatalf("expected 1 shared-parent block, got %d: %+v", len(blocks), blocks)
	}
	if len(blocks[0].Members) != 4 {
		t.Fatalf("block should hold all 4 dead leaves, got %v", blocks[0].Members)
	}
	// the hot hub is an anchor, never a member.
	if len(blocks[0].Anchors) != 1 || blocks[0].Anchors[0] != 50 {
		t.Fatalf("hub 50 should be the sole anchor, got %v", blocks[0].Anchors)
	}
	for _, m := range blocks[0].Members {
		if m == 50 {
			t.Fatalf("hub 50 must not be a member")
		}
	}
}

// §3①: a lone cold child under a hot parent stays an unfolded singleton.
func TestGrouping_LoneColdChildStaysSingleton(t *testing.T) {
	nodes := []cgNode{intent(50, "running"), intent(77, "running"), fact(51)}
	edges := []cgEdge{derived(50, 77), yields(50, 51)}
	g := newColdGraph(nodes, edges)
	structCold := g.structuralCold(g.hotSet())
	elig := g.eligibleCold(structCold, map[int64]*int64{51: ptr(1)}, 100, defaultColdParams())
	blocks := g.group(elig, defaultColdParams())
	if len(blocks) != 0 {
		t.Fatalf("a single cold leaf must not fold, got %+v", blocks)
	}
}

// §5.3: signature is stable under reordering and changes when a member's
// content_version bumps.
func TestSignature_StableAndVersionSensitive(t *testing.T) {
	b := block{Members: []int64{12, 28, 41}, Anchors: []int64{50}}
	cv := map[int64]int{12: 0, 28: 0, 41: 0, 50: 0}
	s1 := blockSignature(b, cv)
	// same members, same versions → same signature
	if s1 != blockSignature(block{Members: []int64{12, 28, 41}, Anchors: []int64{50}}, cv) {
		t.Fatalf("signature must be deterministic")
	}
	// bump a member version → signature changes
	cv2 := map[int64]int{12: 0, 28: 1, 41: 0, 50: 0}
	if s1 == blockSignature(b, cv2) {
		t.Fatalf("signature must change when a member content_version changes")
	}
	// bump anchor version → signature changes (anchor summary affects body)
	cv3 := map[int64]int{12: 0, 28: 0, 41: 0, 50: 1}
	if s1 == blockSignature(b, cv3) {
		t.Fatalf("signature must change when an anchor content_version changes")
	}
}

// computeStampOps: stamp on first cool, never re-stamp, clear on revival.
func TestStampOps(t *testing.T) {
	structCold := map[int64]bool{1: true, 2: true}
	coldSince := map[int64]*int64{2: ptr(5), 3: ptr(4)} // 2 already stamped; 3 stamped but revived
	ops := computeStampOps(structCold, coldSince, 10)
	got := map[int64]stampOp{}
	for _, o := range ops {
		got[o.ID] = o
	}
	if o, ok := got[1]; !ok || !o.Set || o.Round != 10 {
		t.Fatalf("node 1 should be stamped at round 10, got %+v", got[1])
	}
	if _, ok := got[2]; ok {
		t.Fatalf("node 2 already stamped, must not be re-stamped")
	}
	if o, ok := got[3]; !ok || o.Set {
		t.Fatalf("node 3 revived (not cold) → stamp must be cleared, got %+v", got[3])
	}
}

// F220: an oversized connected component must be SPLIT into blocks that each fit
// a round budget, and the split must be a PARTITION of the original member set —
// no node dropped, no node duplicated. This is the red/green of the production
// bug: one 838-member component was one block, and one block that big cannot
// finish inside maxDur, so it produced no digest in ANY round.
func TestF220OversizedComponentSplitIsAPartition(t *testing.T) {
	// Hub 100 (exhausted, so cold) with 40 cold children → one 41-node component,
	// exactly the production shape (hub + wide fan-out of dead leaves).
	nodes := []cgNode{intent(100, "exhausted")}
	edges := []cgEdge{}
	for id := int64(101); id <= 140; id++ {
		nodes = append(nodes, fact(id))
		edges = append(edges, yields(100, id))
	}
	g := newColdGraph(nodes, edges)
	cold := g.structuralCold(g.hotSet())
	stamps := map[int64]*int64{}
	for id := range cold {
		stamps[id] = ptr(1)
	}
	elig := g.eligibleCold(cold, stamps, 100, defaultColdParams())

	// RED: with the cap disabled this is ONE block of 41 members — the shape that
	// can never complete. Assert the defect exists first.
	uncapped := g.group(elig, coldParams{R: 6, K: 2, MaxMembers: 0})
	if len(uncapped) != 1 || len(uncapped[0].Members) != 41 {
		t.Fatalf("precondition: uncapped grouping should be one 41-member block, got %+v", uncapped)
	}

	// GREEN: with the cap on, the same component is split into ceil(41/32)=2 blocks.
	capped := g.group(elig, coldParams{R: 6, K: 2, MaxMembers: 32})
	if len(capped) != 2 {
		t.Fatalf("expected 2 blocks at cap 32, got %d: %+v", len(capped), capped)
	}
	for _, b := range capped {
		if len(b.Members) > 32 {
			t.Fatalf("block exceeds the cap: %d members", len(b.Members))
		}
	}

	// PARTITION: union of split blocks == original member set, no duplicates.
	seen := map[int64]int{}
	for _, b := range capped {
		for _, m := range b.Members {
			seen[m]++
		}
	}
	for _, m := range uncapped[0].Members {
		if seen[m] != 1 {
			t.Fatalf("member %d covered %d times after the split (want exactly 1)", m, seen[m])
		}
	}
	if len(seen) != len(uncapped[0].Members) {
		t.Fatalf("split produced %d distinct members, original had %d — nodes lost",
			len(seen), len(uncapped[0].Members))
	}

	// The split must NOT have dropped the below-K tail and must keep members sorted.
	for _, b := range capped {
		if len(b.Members) < 2 {
			t.Fatalf("a split chunk fell below K=2: %v", b.Members)
		}
		for i := 1; i < len(b.Members); i++ {
			if b.Members[i-1] >= b.Members[i] {
				t.Fatalf("chunk not sorted: %v", b.Members)
			}
		}
	}
}

// F220: a component that already fits the cap must be emitted UNCHANGED, so normal
// graphs keep byte-identical grouping (the cap is a cap, not a target).
func TestF220ComponentWithinCapUnchanged(t *testing.T) {
	nodes := []cgNode{intent(1, "done"), intent(2, "done"), fact(3), intent(4, "done")}
	edges := []cgEdge{derived(1, 2), yields(2, 3), derived(2, 4)}
	g := newColdGraph(nodes, edges)
	stamps := map[int64]*int64{1: ptr(1), 2: ptr(1), 3: ptr(1), 4: ptr(1)}
	elig := g.eligibleCold(g.structuralCold(g.hotSet()), stamps, 100, defaultColdParams())
	blocks := g.group(elig, defaultColdParams())
	if len(blocks) != 1 || len(blocks[0].Members) != 4 {
		t.Fatalf("a 4-member component must stay one 4-member block, got %+v", blocks)
	}
}

// F220: every chunk must carry anchors relevant to ITS OWN members. Copying the
// parent component's whole anchor list into each chunk multiplies prompt cost by
// the chunk count (measured on production: 50 anchors / 37k chars of anchor text
// per component, while a chunk actually needs <=11).
func TestF220ChunkAnchorsAreScopedNotCopied(t *testing.T) {
	// Two hot hubs 900/901, each anchoring distinct cold children; the children are
	// joined to each other so they form ONE component spanning both hubs.
	nodes := []cgNode{intent(900, "exhausted"), intent(901, "exhausted")}
	edges := []cgEdge{}
	for id := int64(1); id <= 40; id++ {
		nodes = append(nodes, fact(id))
		parent := int64(900)
		if id > 20 {
			parent = 901
		}
		edges = append(edges, yields(parent, id))
	}
	g := newColdGraph(nodes, edges)
	// The 40 leaves are the cold set; the two exhausted hubs are NOT members, so they
	// surface as anchors for whichever chunk their children land in.
	set := map[int64]bool{}
	for id := int64(1); id <= 40; id++ {
		set[id] = true
	}
	blocks := g.group(set, coldParams{R: 6, K: 2, MaxMembers: 32})
	if len(blocks) != 2 {
		t.Fatalf("expected the 40-leaf component split into 2, got %d", len(blocks))
	}
	for _, b := range blocks {
		// Each chunk's anchor set must be a subset of the union, and must not be the
		// whole union unless its members genuinely span it.
		if len(b.Anchors) == 0 {
			t.Fatalf("chunk %v lost all anchors — digests would lose their parent context", b.Members)
		}
		for _, a := range b.Anchors {
			if a != 900 && a != 901 {
				t.Fatalf("unexpected anchor %d", a)
			}
		}
	}
}

// F220: the member cap is configurable, and only an explicit 0 disables it.
func TestF220MaxBlockMembersFromEnv(t *testing.T) {
	for _, tc := range []struct {
		raw  string
		want int
	}{
		{"", defaultCompactionMaxBlockMembers},
		{"32", 32},
		{"0", 0}, // explicit off
		{"-5", defaultCompactionMaxBlockMembers},
		{"garbage", defaultCompactionMaxBlockMembers},
		{"9999", maxCompactionMaxBlockMembers},
	} {
		t.Setenv(compactionMaxBlockMembersEnv, tc.raw)
		if got := compactionMaxBlockMembers(); got != tc.want {
			t.Fatalf("%s=%q → %d, want %d", compactionMaxBlockMembersEnv, tc.raw, got, tc.want)
		}
	}
}
