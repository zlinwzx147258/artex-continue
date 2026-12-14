package agent

// F230 / R243 S10 — community partition inside an oversized component.
//
// This file pins the two GUARDS R243 demanded before S10 could ship, plus the
// properties the partition must hold on every graph shape:
//
//	guard ①  no emitted block is below the commit-time K gate (F223/R229);
//	guard ②  MaxMembers=0 groups byte-identically to pre-F220 (one block per
//	          component, nothing re-ordered, nothing split).
//
// The red/green of the actual gain (signature drift, edge retention, cap, sub-K,
// LLM calls) lives in f230_realdata_test.go, which needs the exported production
// graphs and therefore skips unless ARTEX_F230_REALDATA points at them.

import (
	"fmt"
	"sort"
	"testing"
)

// f230BaselinePartition is the PRE-F230 partition, verbatim: one id-sorted list
// cut into cap-sized slices, then the sub-K tail rule. It is the RED arm of every
// comparison below.
func f230BaselinePartition(ids []int64, p coldParams) [][]int64 {
	return mergeSubKTail(splitMembers(ids, p.MaxMembers), p.K)
}

// f230Components recovers the union-find components through the INDEPENDENT oracle
// below. It deliberately does NOT call group(): a guard whose expectation is derived
// from the code it guards cannot detect a mutation of that code (an earlier version
// of this file made exactly that mistake — it read the component list back out of
// group(set, MaxMembers=0), so when the mutation routed the cap-disabled path through
// communities both sides moved together and the guard stayed green).
func f230Components(g *coldGraph, set map[int64]bool, p coldParams) [][]int64 {
	var comps [][]int64
	for _, c := range f230PreF230Group(g, set, coldParams{R: p.R, K: p.K, MaxMembers: 0}) {
		comps = append(comps, c.Members)
	}
	return comps
}

// f230PreF230Group is an independent, test-local implementation of the PRE-F230
// group(): two union-find passes (real cold↔cold edges, then the shared-parent
// singleton rescue), skip components below K, id-sort each component, split at the
// cap, apply the sub-K tail rule, sort blocks by smallest member.
//
// It exists so guard ② has an oracle that shares no code with the implementation it
// checks. If these two ever disagree, one of them is wrong — which is the point.
func f230PreF230Group(g *coldGraph, set map[int64]bool, p coldParams) []block {
	parent := make(map[int64]int64, len(set))
	for id := range set {
		parent[id] = id
	}
	var find func(int64) int64
	find = func(x int64) int64 {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	union := func(a, b int64) {
		ra, rb := find(a), find(b)
		if ra != rb {
			parent[ra] = rb
		}
	}
	// rule ①
	for from := range set {
		for _, to := range g.children[from] {
			if set[to] {
				union(from, to)
			}
		}
	}
	// rule ②
	byParent := map[int64][]int64{}
	comp := map[int64][]int64{}
	for id := range set {
		comp[find(id)] = append(comp[find(id)], id)
	}
	for _, ids := range comp {
		if len(ids) != 1 {
			continue
		}
		s := ids[0]
		for _, par := range g.parents[s] {
			if pn, ok := g.nodes[par]; !ok || pn.Kind == "digest" {
				continue
			}
			byParent[par] = append(byParent[par], s)
		}
	}
	for _, sibs := range byParent {
		if len(sibs) < 2 {
			continue
		}
		for i := 1; i < len(sibs); i++ {
			union(sibs[0], sibs[i])
		}
	}
	comp = map[int64][]int64{}
	for id := range set {
		comp[find(id)] = append(comp[find(id)], id)
	}
	var blocks []block
	for _, ids := range comp {
		if len(ids) < p.K {
			continue
		}
		members := append([]int64(nil), ids...)
		sort.Slice(members, func(i, j int) bool { return members[i] < members[j] })
		for _, m := range mergeSubKTail(splitMembers(members, p.MaxMembers), p.K) {
			blocks = append(blocks, block{Members: m, Anchors: g.anchorsFor(m)})
		}
	}
	sort.Slice(blocks, func(i, j int) bool { return blocks[i].Members[0] < blocks[j].Members[0] })
	return blocks
}

// f230Graph builds a graph from a plain adjacency description.
func f230Graph(t *testing.T, nodes []cgNode, edges []cgEdge) *coldGraph {
	t.Helper()
	return newColdGraph(nodes, edges)
}

// f230Shape builds the production shape R243 measured, at a size the test chooses:
// one settled anchor hub (NOT a member), `hubCount` member sub-hubs chained to each
// other, each sub-hub owning a fan of dead leaf facts.
//
// Why sub-hub fans instead of a plain star: a plain star is ONE flat blob with no
// community structure to find, so it cannot distinguish S10 from the baseline, while
// a plain chain collapses to a single label under label propagation. Fans are what
// production actually looks like (a hub intent whose cold children carry their own
// settled subtrees), and each fan is a distinct community.
//
// TWO ID-LAYOUT DETAILS matter for the sweep, and they are what makes this shape
// able to catch the per-community-merge bug:
//
//   - leaf ids sit BELOW sub-hub ids. Label propagation sweeps in ascending id
//     order; if the hubs came first they would be relabelled to each other before
//     their own leaves were seen, and the fans would fuse into one community. With
//     leaves first, each fan's leaves agree on their hub's label before the hub is
//     visited, and the "smallest label wins" tie-break follows the fan instead of
//     flattening it. A shape that fuses into ONE community cannot emit an interior
//     sub-K tail and would silently pass a broken per-community merge.
//   - each fan is sized so its community is 33 members (31 leaves + hub + ...) in the
//     sub-hub case, i.e. ≡1 (mod cap): splitMembers gives [32, 1], and only a merge
//     applied INSIDE that community rescues the 1. Merging once at component level
//     (the raw S10 variant) leaves it emitted.
//
// The anchor hub 1000000 is excluded from `set` (it stays an anchor), matching the
// real eligible-cold set where the intent that went cold still anchors its facts.
func f230Shape(hubCount, leavesPerHub int) ([]cgNode, []cgEdge, map[int64]bool) {
	if hubCount < 1 {
		hubCount = 1
	}
	nodes := []cgNode{intent(1000000, "exhausted")}
	edges := []cgEdge{derived(1000000, 900000)}
	set := map[int64]bool{}
	for j := 0; j < hubCount; j++ {
		id := int64(900000 + j)
		nodes = append(nodes, intent(id, "exhausted"))
		set[id] = true
	}
	// sub-hubs chained, so the whole thing is ONE union-find component.
	for j := 1; j < hubCount; j++ {
		edges = append(edges, derived(int64(900000+j-1), int64(900000+j)))
	}
	for j := 0; j < hubCount; j++ {
		for i := 0; i < leavesPerHub; i++ {
			id := int64(1000 + j*1000 + i) // below 900000, see the layout note above
			nodes = append(nodes, fact(id))
			edges = append(edges, yields(int64(900000+j), id))
			set[id] = true
		}
	}
	sort.Slice(nodes, func(a, b int) bool { return nodes[a].ID < nodes[b].ID })
	return nodes, edges, set
}

// f230LeavesFor sizes the fans so each community is exactly cap+1 members: the
// split then yields [cap, 1] inside every community, which is precisely the sub-K
// tail R243 found the raw variant leaving behind.
func f230LeavesFor(cap int) int { return cap } // +1 sub-hub = cap+1 per community

// ---------------------------------------------------------------------------
// guard ① — no sub-K block, for every component size and every K
// ---------------------------------------------------------------------------

// TestF230GuardNoSubKBlock: commitBlock discards `len(members) < K` AFTER the LLM
// call is paid, so a sub-K block means a permanently uncovered member plus one
// wasted call per round — the exact F223/R229 failure. R243 found the raw S10
// variant reintroduced it (6 blocks on exp14) because mergeSubKTail only folds the
// LAST chunk of the list it is handed; S10 must therefore merge PER COMMUNITY.
//
// The assertion is in the test, not in production: group() only LOGS a violation
// (logSubKBlocks), because a panic on the compaction path would kill the agent.
func TestF230GuardNoSubKBlock(t *testing.T) {
	const capMembers = 32
	for _, k := range []int{2, 3, 5} {
		for hubs := 1; hubs <= 6; hubs++ {
			for _, leaves := range []int{capMembers, capMembers + 1, capMembers + 2, 2*capMembers + 1} {
				nodes, edges, set := f230Shape(hubs, leaves)
				g := f230Graph(t, nodes, edges)
				blocks := g.group(set, coldParams{R: 6, K: k, MaxMembers: capMembers})
				tag := fmt.Sprintf("K=%d hubs=%d leaves=%d", k, hubs, leaves)
				if got := subKBlockCount(blocks, k); got != 0 {
					sizes := make([]int, 0, len(blocks))
					for _, b := range blocks {
						sizes = append(sizes, len(b.Members))
					}
					t.Fatalf("%s: %d block(s) below K — commitBlock drops them "+
						"(members permanently uncovered, one wasted LLM call per round); "+
						"blockSizes=%v", tag, got, sizes)
				}
				for _, b := range blocks {
					if len(b.Members) > capMembers+k-1 {
						t.Fatalf("%s: block of %d members exceeds cap+K-1=%d",
							tag, len(b.Members), capMembers+k-1)
					}
				}
				// The raw variant (merge only at COMPONENT level) must be OBSERVED to
				// fail on the shapes that can actually show the difference, otherwise
				// this test is not the guard it claims to be. One community cannot
				// differ (merging the only list is merging each community), so the
				// requirement only applies from 2+ communities with an interior tail.
				comms, interiorTail := f230CommunityShape(g, set, k, capMembers)
				rawSubK := f230RawSubK(g, set, k, capMembers)
				if comms >= 2 && interiorTail && rawSubK == 0 {
					t.Fatalf("%s: %d communities with an interior sub-K tail but the RED "+
						"variant emitted no sub-K block — shape cannot exercise the "+
						"per-community merge requirement", tag, comms)
				}
			}
		}
	}
}

// f230CommunityShape reports, for the most oversized component, how many communities
// it has and whether any of them is NOT the last one yet splits into a sub-K tail
// (that interior tail is exactly what a component-level merge cannot rescue).
func f230CommunityShape(g *coldGraph, set map[int64]bool, k, capMembers int) (comms int, interiorTail bool) {
	uncapped := coldParams{R: 6, K: k, MaxMembers: 0}
	for _, comp := range g.group(set, uncapped) {
		if len(comp.Members) <= capMembers {
			continue
		}
		cs := g.communitiesOf(comp.Members)
		if len(cs) > comms {
			comms = len(cs)
		}
		for i, c := range cs {
			if i == len(cs)-1 {
				continue // the final one is what the component-level merge does rescue
			}
			if len(c) == 0 {
				continue
			}
			if chunks := splitMembers(c, capMembers); len(chunks) > 0 && len(chunks[len(chunks)-1]) < k {
				interiorTail = true
			}
		}
	}
	return
}

// f230RawSubK is the RED arm of guard ①: community partition WITHOUT the
// per-community mergeSubKTail (chunks concatenated, then one merge at the end).
// It is the exact variant R243 measured emitting 6 sub-K blocks on exp14.
func f230RawSubK(g *coldGraph, set map[int64]bool, k, capMembers int) int {
	uncapped := coldParams{R: 6, K: k, MaxMembers: 0}
	n := 0
	for _, comp := range g.group(set, uncapped) {
		ids := comp.Members
		if len(ids) <= capMembers {
			continue
		}
		var chunks [][]int64
		for _, comm := range g.communitiesOf(ids) {
			chunks = append(chunks, splitMembers(comm, capMembers)...)
		}
		for _, c := range mergeSubKTail(chunks, k) {
			if len(c) < k {
				n++
			}
		}
	}
	return n
}

// TestF230GuardPartitionPreserved: communities must PARTITION the component — each
// member exactly once, nothing invented, nothing lost. A community pass that
// dropped a member would silently reintroduce the uncovered-member bug by a
// different door.
func TestF230GuardPartitionPreserved(t *testing.T) {
	for hubs := 1; hubs <= 5; hubs++ {
		for _, leaves := range []int{0, 1, 2, 12, 31, 32, 33, 65, 129} {
			nodes, edges, set := f230Shape(hubs, leaves)
			g := f230Graph(t, nodes, edges)
			blocks := g.group(set, coldParams{R: 6, K: 2, MaxMembers: 32})
			tag := fmt.Sprintf("hubs=%d leaves=%d", hubs, leaves)

			// foldable components only: group() skips components below K by design.
			foldable := map[int64]bool{}
			for _, c := range f230Components(g, set, coldParams{R: 6, K: 2, MaxMembers: 0}) {
				if len(c) < 2 {
					continue
				}
				for _, m := range c {
					foldable[m] = true
				}
			}
			seen := map[int64]int{}
			for _, b := range blocks {
				for _, m := range b.Members {
					seen[m]++
				}
				for i := 1; i < len(b.Members); i++ {
					if b.Members[i-1] >= b.Members[i] {
						t.Fatalf("%s: block not sorted ascending: %v", tag, b.Members)
					}
				}
			}
			if len(seen) != len(foldable) {
				t.Fatalf("%s: emitted %d distinct members, foldable components hold %d",
					tag, len(seen), len(foldable))
			}
			for m := range foldable {
				if seen[m] != 1 {
					t.Fatalf("%s: member %d covered %d times, want 1", tag, m, seen[m])
				}
			}
			for m := range seen {
				if !set[m] {
					t.Fatalf("%s: block contains non-member %d", tag, m)
				}
			}
		}
	}
}

// ---------------------------------------------------------------------------
// guard ② — MaxMembers=0 is byte-identical to pre-F220
// ---------------------------------------------------------------------------

// TestF230GuardCapDisabledIsByteIdentical: the documented revert is
// ARTEX_COMPACTION_MAX_BLOCK_MEMBERS=0 "grouping as before F220". The community
// logic must therefore not run at all when the cap is off — otherwise the revert
// would silently keep producing S10 grouping, breaking the contract R243 listed as
// risk ③.
//
// "Byte-identical" is checked two ways: against the pre-F230 formula applied to the
// same component list, and by requiring exactly one block per component whose
// members are the component's ids in ascending order.
func TestF230GuardCapDisabledIsByteIdentical(t *testing.T) {
	shapes := []struct {
		name  string
		nodes []cgNode
		edges []cgEdge
		set   map[int64]bool
	}{
		{name: "chain", nodes: []cgNode{intent(1, "done"), intent(2, "done"), fact(3), intent(4, "done")},
			edges: []cgEdge{derived(1, 2), yields(2, 3), derived(2, 4)},
			set:   map[int64]bool{1: true, 2: true, 3: true, 4: true}},
	}
	for _, n := range []int{1, 2, 31, 32, 33, 34, 65, 66, 129, 200} {
		nodes, edges, set := f230Shape(2, n)
		shapes = append(shapes, struct {
			name  string
			nodes []cgNode
			edges []cgEdge
			set   map[int64]bool
		}{name: "fan-" + sizeName(n), nodes: nodes, edges: edges, set: set})
	}
	for _, sh := range shapes {
		g := f230Graph(t, sh.nodes, sh.edges)
		p := coldParams{R: 6, K: 2, MaxMembers: 0}
		got := g.group(sh.set, p)

		// (a) it must not call the community path: partitionComponent returns the
		// pre-F230 formula's output unchanged.
		comps := f230Components(g, sh.set, coldParams{R: 6, K: 2, MaxMembers: 32})
		var want [][]int64
		for _, c := range comps {
			want = append(want, f230BaselinePartition(c, p)...)
		}
		sort.Slice(want, func(i, j int) bool { return want[i][0] < want[j][0] })
		if len(got) != len(want) {
			t.Fatalf("%s: uncapped grouping has %d blocks, pre-F220 formula gives %d",
				sh.name, len(got), len(want))
		}
		for i := range want {
			if len(got[i].Members) != len(want[i]) {
				t.Fatalf("%s: block %d has %d members, want %d", sh.name, i, len(got[i].Members), len(want[i]))
			}
			for j := range want[i] {
				if got[i].Members[j] != want[i][j] {
					t.Fatalf("%s: block %d member %d = %d, want %d", sh.name, i, j, got[i].Members[j], want[i][j])
				}
			}
		}

		// (b) one block per component, members == the component verbatim.
		if len(got) != len(comps) {
			t.Fatalf("%s: uncapped grouping emitted %d blocks for %d components",
				sh.name, len(got), len(comps))
		}
		for i := range comps {
			if len(got[i].Members) != len(comps[i]) {
				t.Fatalf("%s: component %d emitted as %d members, want %d",
					sh.name, i, len(got[i].Members), len(comps[i]))
			}
			for j := range comps[i] {
				if got[i].Members[j] != comps[i][j] {
					t.Fatalf("%s: component %d member %d = %d, want %d",
						sh.name, i, j, got[i].Members[j], comps[i][j])
				}
			}
		}
	}
}

// TestF230WithinCapComponentUnchanged: 244 of the 261 production components are
// already ≤ cap, so S10 must not touch them at all (re-ordering them would be pure
// risk — R243). Byte equality with the pre-F230 formula is the check.
func TestF230WithinCapComponentUnchanged(t *testing.T) {
	type fanCase struct{ hubs, leaves int }
	for _, fc := range []fanCase{{1, 1}, {1, 2}, {1, 15}, {2, 1}, {2, 5}, {2, 14}, {3, 4}, {4, 6}} {
		hubs, leaves := fc.hubs, fc.leaves
		nodes, edges, set := f230Shape(hubs, leaves)
		g := f230Graph(t, nodes, edges)
		p := coldParams{R: 6, K: 2, MaxMembers: 32}
		got := g.group(set, p)
		n := hubs + hubs*leaves

		comps := f230Components(g, set, p)
		var want [][]int64
		for _, c := range comps {
			if len(c) > p.MaxMembers {
				t.Fatalf("hubs=%d leaves=%d: shape exceeded the cap (%d members) — this "+
					"test is only meaningful for within-cap components", hubs, leaves, len(c))
			}
			want = append(want, f230BaselinePartition(c, p)...)
		}
		sort.Slice(want, func(i, j int) bool { return want[i][0] < want[j][0] })
		if len(got) != len(want) {
			t.Fatalf("n=%d: %d blocks, baseline gives %d", n, len(got), len(want))
		}
		for i := range want {
			if len(got[i].Members) != len(want[i]) {
				t.Fatalf("n=%d: block %d has %d members, baseline %d", n, i, len(got[i].Members), len(want[i]))
			}
			for j := range want[i] {
				if got[i].Members[j] != want[i][j] {
					t.Fatalf("n=%d: within-cap component changed: block %d = %v, baseline %v",
						n, i, got[i].Members, want[i])
				}
			}
		}
	}
}

// ---------------------------------------------------------------------------
// determinism + performance
// ---------------------------------------------------------------------------

// TestF230Deterministic: grouping is re-run every round and compared by signature,
// so the community pass must be a pure function of the input set. Go randomises map
// iteration; the implementation walks ids in ascending order and breaks ties to the
// smallest label id precisely so that this holds.
func TestF230Deterministic(t *testing.T) {
	for _, n := range []int{33, 100, 257} {
		nodes, edges, set := f230Shape(2, n) // 2 sub-hubs → n+2 members
		first := f230Graph(t, nodes, edges).group(set, coldParams{R: 6, K: 2, MaxMembers: 32})
		for run := 0; run < 5; run++ {
			again := f230Graph(t, nodes, edges).group(set, coldParams{R: 6, K: 2, MaxMembers: 32})
			if len(again) != len(first) {
				t.Fatalf("n=%d run %d: block count %d != %d", n, run, len(again), len(first))
			}
			for i := range first {
				if len(again[i].Members) != len(first[i].Members) {
					t.Fatalf("n=%d run %d: block %d size %d != %d", n, run, i, len(again[i].Members), len(first[i].Members))
				}
				for j := range first[i].Members {
					if again[i].Members[j] != first[i].Members[j] {
						t.Fatalf("n=%d run %d: block %d member %d differs", n, run, i, j)
					}
				}
			}
		}
	}
}

// TestF230LargeComponentStaysFast: production has held components of ~6537 members.
// Label propagation is O(E) per sweep with a hard cap of 12 sweeps, so this must not
// blow up; the test only fails on a gross regression (it is not a benchmark).
func TestF230LargeComponentStaysFast(t *testing.T) {
	const leaves = 6537
	nodes, edges, set := f230Shape(2, leaves) // 2 sub-hubs → 6539 members
	g := f230Graph(t, nodes, edges)
	blocks := g.group(set, coldParams{R: 6, K: 2, MaxMembers: 32})
	seen := 0
	for _, b := range blocks {
		seen += len(b.Members)
		if len(b.Members) > 32+1 {
			t.Fatalf("block of %d members at cap 32 (K=2)", len(b.Members))
		}
	}
	if seen != len(set) {
		t.Fatalf("huge component: emitted %d members, want %d", seen, len(set))
	}
}
