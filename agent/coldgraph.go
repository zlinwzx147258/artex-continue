package agent

// cold-digest §2/§3: pure graph algorithms for cold-node compression.
//
// This file is deliberately free of any DB or LLM dependency so the hot/cold
// judgment, connectivity grouping (§3) and the same-parent singleton rescue
// (§3.1) can be unit-tested in isolation. Callers translate db.Node/db.Edge into
// the light cgNode/cgEdge structs and feed the per-node bookkeeping (cold_since
// stamps, content versions) alongside.
//
// Edge direction convention (matches db + agent/tools.go graphOverviewData):
// every edge From→To means From is the parent/upstream and To the child/
// downstream, for ALL relations (yields: intent→fact, derived_from/spawns:
// parent→child). "Downstream" therefore follows From→To.

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"log"
	"sort"

	"github.com/Autumn-27/artex/db"
)

// cgNode is the minimal node view the cold-graph algorithms need.
type cgNode struct {
	ID    int64
	Kind  string
	State string
}

// cgEdge is one exploration edge (From = parent/upstream, To = child/downstream).
type cgEdge struct {
	From int64
	Rel  string
	To   int64
}

// coldParams are the tunable thresholds (cold-digest §7).
type coldParams struct {
	R int // debounce: a node must be continuously inactive ≥R planner rounds (§7 R=6)
	K int // min block size to fold; K=2 skips only degenerate singletons (§7 K=2)
	// MaxMembers caps how many members ONE foldable block may hold (F220). 0 or
	// negative disables the cap entirely, which is the pre-F220 behaviour.
	//
	// This is the knob that makes the block queue DRAIN. See splitMembers: the
	// round budget is a wall clock, so the only thing that matters for progress is
	// how much LLM work is in flight, and a single block larger than the budget can
	// never produce a digest at all.
	MaxMembers int
}

func defaultColdParams() coldParams {
	return coldParams{R: 6, K: 2, MaxMembers: defaultCompactionMaxBlockMembers}
}

// coldGraph is an in-memory adjacency view over real exploration edges. The
// derived view layer (kind=digest nodes, rel=covers edges) is filtered out at
// construction so it can never distort causal reachability or grouping (§2/§3).
type coldGraph struct {
	nodes    map[int64]cgNode
	children map[int64][]int64 // From → [To]   (downstream)
	parents  map[int64][]int64 // To   → [From] (upstream)
}

func newColdGraph(nodes []cgNode, edges []cgEdge) *coldGraph {
	g := &coldGraph{
		nodes:    make(map[int64]cgNode, len(nodes)),
		children: map[int64][]int64{},
		parents:  map[int64][]int64{},
	}
	for _, n := range nodes {
		// A digest node is the derived view layer, not exploration causality: it must
		// never enter g.nodes, or hotSet/structuralCold/group would see it as a node
		// and it could surface as an anchor or a folding candidate. digest KINDS are
		// skipped here; its covers EDGES are skipped in the loop below.
		if n.Kind == db.KindDigest {
			continue
		}
		g.nodes[n.ID] = n
	}
	for _, e := range edges {
		if e.Rel == db.RelCovers { // derived view layer, not exploration causality (§2/§3)
			continue
		}
		if _, ok := g.nodes[e.From]; !ok {
			continue
		}
		if _, ok := g.nodes[e.To]; !ok {
			continue
		}
		g.children[e.From] = append(g.children[e.From], e.To)
		g.parents[e.To] = append(g.parents[e.To], e.From)
	}
	return g
}

// isLiveIntent reports whether a node is a not-yet-settled intent — the frontier
// that keeps its ancestors hot. paused counts as live (it may still resume);
// settled = done/blocked/exhausted/stopped.
func isLiveIntent(n cgNode) bool {
	if n.Kind != db.KindIntent {
		return false
	}
	switch n.State {
	case "open", "running", "paused":
		return true
	}
	return false
}

// foldableKind reports whether a node kind is eligible for folding at all (§2:
// only fact and settled intent; finding/goal/hint/begin/digest never fold).
func foldableKind(k string) bool { return k == db.KindIntent || k == db.KindFact }

// hotSet computes the hot nodes (§2 rule 1+2): a node is hot iff it can reach a
// live intent by going downstream (it is an ancestor of a live intent), OR it is
// a live intent, OR it is a direct child of a live intent (rule 1: an open/
// running intent's freshly produced facts stay hot). Everything else is cold-
// eligible. "Any live branch keeps the whole chain hot" falls out of ancestor
// marking. Iterative (no recursion) to tolerate deep chains and cycles.
func (g *coldGraph) hotSet() map[int64]bool {
	hot := map[int64]bool{}
	var stack []int64
	for _, n := range g.nodes {
		if isLiveIntent(n) {
			stack = append(stack, n.ID)
		}
	}
	// Walk upstream from every live intent, marking all ancestors hot.
	for len(stack) > 0 {
		id := stack[len(stack)-1]
		stack = stack[:len(stack)-1]
		if hot[id] {
			continue
		}
		hot[id] = true
		stack = append(stack, g.parents[id]...)
	}
	// A live intent's direct children (its fresh facts) stay hot (rule 1).
	for _, n := range g.nodes {
		if isLiveIntent(n) {
			for _, c := range g.children[n.ID] {
				hot[c] = true
			}
		}
	}
	return hot
}

// structuralCold is the set of foldable nodes that are currently not hot — i.e.
// settled + blood-inactive (§2 rules 1+2), before the ≥R debounce is applied.
func (g *coldGraph) structuralCold(hot map[int64]bool) map[int64]bool {
	cold := map[int64]bool{}
	for id, n := range g.nodes {
		if foldableKind(n.Kind) && !hot[id] {
			cold[id] = true
		}
	}
	return cold
}

// stampOp is one cold_since_round bookkeeping change (§2.3): Set=true stamps the
// round a node went cold; Set=false clears the stamp (the node revived / turned
// hot again).
type stampOp struct {
	ID    int64
	Set   bool
	Round int64
}

// computeStampOps derives the cold_since_round updates for this round. It stamps
// a node the round it FIRST goes cold (empty→round_no) and clears the stamp when
// it is no longer cold. It never re-stamps an already-stamped cold node — that is
// what preserves "how long it has been cold" (§2.3: measure the round it turned
// cold, not the round it last turned hot). coldSince maps node id → stamp (nil =
// unstamped / hot).
func computeStampOps(structCold map[int64]bool, coldSince map[int64]*int64, roundNo int64) []stampOp {
	var ops []stampOp
	seen := map[int64]bool{}
	for id := range structCold {
		seen[id] = true
		if coldSince[id] == nil {
			ops = append(ops, stampOp{ID: id, Set: true, Round: roundNo})
		}
	}
	// Clear stamps on nodes that are stamped but no longer cold (revived/hot).
	for id, cs := range coldSince {
		if cs != nil && !seen[id] {
			ops = append(ops, stampOp{ID: id, Set: false})
		}
	}
	sort.Slice(ops, func(i, j int) bool { return ops[i].ID < ops[j].ID })
	return ops
}

// eligibleCold narrows structuralCold to nodes that have been continuously cold
// for ≥R rounds (§2.3 / §3②). A node with no stamp, or one that has not yet
// aged R rounds, is held in the hot region a while longer (bias to conservative).
func (g *coldGraph) eligibleCold(structCold map[int64]bool, coldSince map[int64]*int64, roundNo int64, p coldParams) map[int64]bool {
	out := map[int64]bool{}
	for id := range structCold {
		if cs := coldSince[id]; cs != nil && roundNo-*cs >= int64(p.R) {
			out[id] = true
		}
	}
	return out
}

// block is a group of cold nodes to fold into one digest, plus the external
// parent nodes that anchor them (§3.1 "父作锚不作成员"): anchors are fed to the
// compressor as context but never become members / never get a covers edge.
type block struct {
	Members []int64 // sorted; the nodes this digest covers
	Anchors []int64 // sorted; external (non-member) parents, context only
}

// group partitions `set` into foldable blocks (§3 + §3.1). Two passes of
// union-find:
//
//	rule ①  connect cold nodes joined by a real exploration edge (§3);
//	rule ②  connect the LEFTOVER singletons that share a common direct parent
//	        (§3.1 — rescues the "hot hub + flat dead leaves" fan-out), without
//	        disturbing any already-formed ≥2 block.
//
// Only components of size ≥K survive (§3① skips degenerate singletons).
func (g *coldGraph) group(set map[int64]bool, p coldParams) []block {
	uf := newUnionFind(set)
	// rule ①: real cold↔cold edges.
	for from := range set {
		for _, to := range g.children[from] {
			if set[to] {
				uf.union(from, to)
			}
		}
	}
	// rule ②: leftover singletons sharing a common parent.
	comps := uf.components()
	byParent := map[int64][]int64{}
	for _, ids := range comps {
		if len(ids) != 1 {
			continue // only rescue singletons; never re-shuffle ≥2 blocks
		}
		s := ids[0]
		for _, par := range g.parents[s] {
			if g.nodes[par].Kind == db.KindDigest { // anchor must be a real node, not a digest
				continue
			}
			byParent[par] = append(byParent[par], s)
		}
	}
	for _, sibs := range byParent {
		if len(sibs) < 2 {
			continue // a lone cold child under a parent stays a true singleton (§3①)
		}
		for i := 1; i < len(sibs); i++ {
			uf.union(sibs[0], sibs[i])
		}
	}
	// Emit surviving components as blocks, each with its external-parent anchors.
	comps = uf.components()
	var blocks []block
	for _, ids := range comps {
		if len(ids) < p.K {
			continue
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })
		// F220: a component can be arbitrarily large — in production one connected
		// component held 838 members (and an earlier batch 6537) because a single hub
		// intent had ~230 cold children. Such a component is ONE block, and one block
		// that big cannot finish inside a round budget, so it produced no digest at
		// all, round after round. Split it into sub-blocks before emitting.
		//
		// F223/R229: the K check above is a property of the COMPONENT, but K is
		// enforced at commit time on the BLOCK (commitBlock: len(members) < K). Those
		// two only agree when the component is emitted whole, so a split can emit a
		// sub-K tail that nothing will ever fold: at cap=32, a 33-member component
		// becomes [32, 1], and the 1-member tail costs one LLM call every round
		// (compressBlock) only to be dropped by commitBlock — the member stays
		// permanently uncovered AND the call is paid again next round. Merge such a
		// tail into the preceding chunk instead: the previous chunk grows by at most
		// K-1 members (a bounded, one-off overshoot of the cap) and every member is
		// covered. See mergeSubKTail for why overshooting beats dropping.
		// F230/S10 (R243): the cap alone still cuts ONE id-sorted list, so a single
		// member leaving the eligible set shifts every slice boundary after it inside
		// that component (R243 measured 2.85 of the 4.38 changed signatures per
		// churn event as pure "slice translation", 65% of the drift). partitionComponent
		// keeps the same split+merge shape but makes each BOUNDARY LOCAL to a graph
		// community, so a change in one community cannot move another community's
		// slices. Components that already fit the cap are returned untouched (244 of
		// the 261 production components), which is why the common path — and the whole
		// MaxMembers=0 path — stays byte-identical to pre-F230.
		for _, members := range g.partitionComponent(ids, p) {
			blocks = append(blocks, block{Members: members, Anchors: g.anchorsFor(members)})
		}
	}
	// Deterministic order: by smallest member id.
	sort.Slice(blocks, func(i, j int) bool { return blocks[i].Members[0] < blocks[j].Members[0] })
	// F230 guard ① (R243 前置守卫): every block handed to the compressor must be
	// foldable, i.e. ≥ K members, or commitBlock discards it after paying for the
	// LLM call (F223/R229). Non-fatal BY DESIGN: this runs on the production
	// compaction path every round, so a panic here would take the agent down; the
	// logging makes a violation observable and the tests assert it (f230_*.go).
	logSubKBlocks(blocks, p.K)
	return blocks
}

// logSubKBlocks reports — never panics on — emitted blocks below the commit-time K
// gate. See group() for why this is a log and not an assertion.
func logSubKBlocks(blocks []block, k int) {
	n := subKBlockCount(blocks, k)
	if n == 0 {
		return
	}
	log.Printf("[coldgraph] F230 guard①: %d/%d emitted block(s) below K=%d — "+
		"commitBlock will discard them (F223/R229 failure mode)", n, len(blocks), k)
}

// subKBlockCount counts emitted blocks smaller than k. commitBlock rejects those
// (compaction.go `len(members) < c.params.K`), so their members stay permanently
// uncovered and every round pays one wasted LLM call for them.
func subKBlockCount(blocks []block, k int) int {
	n := 0
	for _, b := range blocks {
		if len(b.Members) < k {
			n++
		}
	}
	return n
}

// anchorsFor returns the sorted external (non-digest) parents of members that are
// not themselves in members — the §3.1 "父作锚不作成员" context set.
//
// It is computed per emitted block rather than once per component because F220 can
// split one component into several blocks, and each sub-block needs its OWN anchor
// list. Copying the parent component's full anchor list into every sub-block would
// multiply the prompt cost by the number of chunks (measured on the production
// 838-member component: 50 anchors / 37k chars of anchor summary text, against a
// per-chunk actual need of ≤11 anchors). Anchors are context only, so narrowing
// them to the parents actually relevant to this sub-block loses nothing.
func (g *coldGraph) anchorsFor(members []int64) []int64 {
	memberSet := make(map[int64]bool, len(members))
	for _, m := range members {
		memberSet[m] = true
	}
	anchorSet := map[int64]bool{}
	for _, m := range members {
		for _, par := range g.parents[m] {
			if memberSet[par] {
				continue
			}
			pn, ok := g.nodes[par]
			if !ok || pn.Kind == db.KindDigest {
				continue
			}
			anchorSet[par] = true
		}
	}
	anchors := make([]int64, 0, len(anchorSet))
	for a := range anchorSet {
		anchors = append(anchors, a)
	}
	sort.Slice(anchors, func(i, j int) bool { return anchors[i] < anchors[j] })
	return anchors
}

// partitionComponent turns ONE component's sorted member list into the emitted
// blocks, applying the cap with a LOCAL boundary per graph community
// (F230 / R243 S10).
//
// WHY THIS EXISTS. The cap (F220) removed one failure mode (a digest that can never
// finish) and introduced another: it cuts ONE id-sorted list, so removing a single
// member shifts every slice boundary AFTER it inside that component. R243 measured
// this causally on three real production graphs — of 4.38 changed block signatures
// per single-member churn event, 0.97 were the victim's own block (unavoidable),
// 0.55 were components genuinely re-grouped by union-find (nothing to do with the
// partition), and 2.85 — 65% — were pure slice translation inside an unchanged
// component. That is the part this function removes.
//
// WHY COMMUNITIES AND NOT HASH BUCKETS (R243 rejected hash on two measured
// regressions): hash buckets keep ~19–40% of intra-block causal edges (baseline
// 78–82%, S10 87–94%) because hashing scatters a causal neighbourhood across
// buckets, and they additionally emit sub-K blocks that commitBlock discards.
//
// COMMUNITY DETECTION = LABEL PROPAGATION (one pass per iteration over the
// component's members in ascending id order, adopting the plurality label among
// in-component neighbours; ties broken to the SMALLEST label id). Chosen over
// Louvain because:
//   - Louvain needs modularity accounting and repeated aggregation levels, i.e.
//     O(E log n) with several passes; label propagation is plain O(E) per sweep
//     with no global state. R243 measured the whole-graph group() at 1.6ms → 5.5ms
//     with label propagation (≈+4ms per round), which is noise against a round
//     that spends LLM calls.
//   - Determinism is the hard requirement for signature stability. Label
//     propagation seeded with id order and tie-breaking to the smallest label is a
//     pure function of the member set; Louvain's aggregation order (and any
//     modularity-gain tie) is easy to get non-deterministic. R243 verified
//     byte-equal results across 2 runs × 3 datasets × 7 strategies.
//   - It only has to be GOOD ENOUGH to keep a causal neighbourhood on one side of a
//     boundary; it is not a clustering objective anyone consumes downstream.
//
// WHY THE FAN-OUT HUB DOES NOT COLLAPSE INTO ONE COMMUNITY: neighbours include
// BOTH directions (children and parents), and each member still counts its own
// label's support, so a degree-230 hub does not drag its leaves together as long
// as the leaves' own subtrees are dense. R243 measured edge retention rising
// 82.2%→94.8% / 82.7%→91.7% / 78.4%→87.4%, which is the empirical answer.
//
// CRITICAL DETAIL — PER-COMMUNITY mergeSubKTail. mergeSubKTail only folds the LAST
// chunk of the list it is given, so concatenating the per-community chunk runs and
// merging once at the end leaves an early community's sub-K tail unmerged and
// emitted (R243 measured 6 such blocks on exp14 with the raw variant; the current
// code emits zero). Each community therefore runs splitMembers AND mergeSubKTail
// on its own, so the F223/R229 guarantee holds per community and the emitted block
// count of sub-K blocks stays zero.
//
// The cost is the same bounded overshoot the pre-existing code documents: a
// community whose size is ≡1 (mod cap) grows its last chunk by at most K-1, so
// maxSize ≤ cap + (K-1) — identical to the baseline bound, just with a per-community
// −1 remainder instead of a per-component one.
//
// This function is a NO-OP (returns the exact same single-element slice the caller
// would have produced) when the cap is disabled or the component already fits it.
// That is what makes MaxMembers=0 byte-identical to pre-F220 grouping and keeps the
// documented revert contract, and it is also why 244 of the 261 production
// components never reach the community code at all (R243: only 17 components exceed
// the cap, yet they hold 63% of the members).
func (g *coldGraph) partitionComponent(ids []int64, p coldParams) [][]int64 {
	if p.MaxMembers <= 0 || len(ids) <= p.MaxMembers {
		// Unchanged path: exactly what splitMembers+mergeSubKTail produced before
		// F230, including the "whole component is one block" case.
		return mergeSubKTail(splitMembers(ids, p.MaxMembers), p.K)
	}
	// Capacity is only a hint, and it must not divide by p.MaxMembers: a caller may
	// pass 0 (cap disabled) and reach here through a future edit, and a divide by
	// zero on the compaction path is an agent crash, not a wrong grouping.
	capHint := 8
	if p.MaxMembers > 0 {
		capHint = len(ids)/p.MaxMembers + 2
	}
	out := make([][]int64, 0, capHint)
	// Sub-K communities are coalesced BEFORE any splitting, never appended to an
	// already-emitted chunk. Appending afterwards is what made an earlier version of
	// this function grow a single block without bound: a component whose members have
	// no eligible-cold edges at all (every leaf hanging off one hot hub — the rival
	// case F223's tests use) becomes n one-member communities, and folding each into
	// the previous emitted chunk produced ONE n-member block, i.e. exactly the
	// oversized block F220 exists to prevent. Coalescing first keeps the guarantee
	// that each emitted group is split at the cap like any other.
	var pending []int64
	flush := func(group []int64) {
		if len(group) == 0 {
			return
		}
		for _, chunk := range mergeSubKTail(splitMembers(group, p.MaxMembers), p.K) {
			out = append(out, chunk)
		}
	}
	for _, members := range g.communitiesOf(ids) {
		if len(members) < p.K {
			pending = append(pending, members...)
			continue
		}
		if len(pending) > 0 {
			group := make([]int64, 0, len(pending)+len(members))
			group = append(group, pending...)
			group = append(group, members...)
			sort.Slice(group, func(i, j int) bool { return group[i] < group[j] })
			pending = nil
			flush(group)
			continue
		}
		flush(members)
	}
	if len(pending) > 0 {
		sort.Slice(pending, func(i, j int) bool { return pending[i] < pending[j] })
		if len(out) > 0 {
			// Fold the leftover into the LAST emitted group and re-split it, so the
			// emitted blocks stay partitioned and capped instead of a bare sub-K tail.
			last := out[len(out)-1]
			out = out[:len(out)-1]
			group := make([]int64, 0, len(last)+len(pending))
			group = append(group, last...)
			group = append(group, pending...)
			sort.Slice(group, func(i, j int) bool { return group[i] < group[j] })
			flush(group)
		} else {
			flush(pending)
		}
	}
	return out
}

// communitiesOf partitions an OVERSIZED component into graph communities via label
// propagation. Input ids must be sorted ascending; the result is a slice of
// member slices, each sorted ascending, ordered by their smallest member id, and
// together they PARTITION ids exactly once (nothing dropped, nothing duplicated).
//
// Only in-component neighbours count, and both edge directions do, so the
// adjacency used here matches the one union-find already used to form the
// component. Every pass walks ids in ascending order (never a map range, whose
// order Go randomises) so the outcome is a pure function of the member set; ties
// resolve to the smallest label id for the same reason.
func (g *coldGraph) communitiesOf(ids []int64) [][]int64 {
	const maxIter = 12 // R243's empirical value; convergence usually in ≤4 on real graphs
	in := make(map[int64]bool, len(ids))
	for _, id := range ids {
		in[id] = true
	}
	label := make(map[int64]int64, len(ids))
	for _, id := range ids {
		label[id] = id
	}
	// Scratch reused across nodes and iterations to keep the O(E) sweep allocation-free
	// in the steady state (a component can hold thousands of members).
	counts := make(map[int64]int, 16)
	for iter := 0; iter < maxIter; iter++ {
		changed := 0
		for _, id := range ids {
			for k := range counts {
				delete(counts, k)
			}
			for _, nb := range g.children[id] {
				if in[nb] {
					counts[label[nb]]++
				}
			}
			for _, nb := range g.parents[id] {
				if in[nb] {
					counts[label[nb]]++
				}
			}
			if len(counts) == 0 {
				continue
			}
			best, bestN := label[id], counts[label[id]]
			for l, n := range counts {
				if n > bestN || (n == bestN && l < best) {
					best, bestN = l, n
				}
			}
			if best != label[id] {
				label[id] = best
				changed++
			}
		}
		if changed == 0 {
			break
		}
	}
	byLabel := make(map[int64][]int64, 8)
	for _, id := range ids { // ascending input ⇒ each bucket stays ascending
		byLabel[label[id]] = append(byLabel[label[id]], id)
	}
	labels := make([]int64, 0, len(byLabel))
	for l := range byLabel {
		labels = append(labels, l)
	}
	sort.Slice(labels, func(i, j int) bool { return labels[i] < labels[j] })
	out := make([][]int64, 0, len(byLabel))
	for _, l := range labels {
		out = append(out, byLabel[l])
	}
	return out
}

// splitMembers breaks one component's sorted member list into ⌈n/maxMembers⌉
// contiguous chunks, or returns it whole when the cap is disabled or already met.
//
// WHY ID ORDER, AND WHY THIS KEEPS THE DIGEST'S MEANING (§5.1/§5.2):
//
// The invariant the graph layer actually relies on is "one member is covered by
// exactly one ACTIVE digest" — that is what keeps the folded state consistent. It
// is NOT "one component ⇒ one digest". This file's header, coldParams and the
// tiered append in minor() all describe folding as incremental: minor folds a
// SUBSET of a component (everything not yet covered), and a later major merges the
// fragments once they are connected (§5.2 "later became connected blocks unify").
// An oversized component was therefore ALREADY being folded piecemeal by the
// tiered-append path whenever part of it was not yet eligible-cold. This change
// makes that the deliberate behaviour for the whole eligible set instead of
// relying on it to happen by accident.
//
// Consequently nothing is dropped and no member is left uncovered:
//   - the chunks partition members exactly (every id lands in exactly one chunk);
//   - each chunk gets its own accurate anchors (see anchorsFor), so a sub-digest is
//     still interpreted against the parent intents it actually hangs off;
//   - intra-chunk lineage edges are still rendered by buildCompressionInput, which
//     walks g.children and keeps only edges with BOTH ends in the same block. Edges
//     that now cross a chunk boundary are not lost: they are the ordinary "two
//     folded fragments of one direction" state that major() re-derives and merges
//     every round (§5.2). Each chunk's signature hashes only its own members +
//     versions + anchors, so an unchanged chunk keeps its digest and costs no LLM
//     call (§5.3).
//
// The only semantic cost is the one §5.2 already accounts for: a digest covers
// fewer nodes at a time, so a reader sees a finer-grained sequence of bodies rather
// than one body spanning the whole component. That is the trade that buys progress:
// a partial digest that EXISTS beats a complete one that never finishes.
func splitMembers(members []int64, maxMembers int) [][]int64 {
	if maxMembers <= 0 || len(members) <= maxMembers {
		return [][]int64{members}
	}
	out := make([][]int64, 0, (len(members)+maxMembers-1)/maxMembers)
	for start := 0; start < len(members); start += maxMembers {
		end := start + maxMembers
		if end > len(members) {
			end = len(members)
		}
		// A trailing chunk of fewer than maxMembers is normal and kept: the chunks
		// must PARTITION the component, so nothing may be discarded here (a dropped
		// tail is exactly the "member permanently uncovered" failure this function
		// exists to prevent). Whether that tail is big enough to be folded is NOT
		// this function's business — it does not even receive K. The caller applies
		// K to the produced chunks (mergeSubKTail), because K is a commit-time
		// property of a block (commitBlock), not of a split.
		chunk := make([]int64, end-start)
		copy(chunk, members[start:end])
		out = append(out, chunk)
	}
	return out
}

// mergeSubKTail merges a final chunk that holds fewer than K members into the chunk
// before it, and returns the chunks otherwise unchanged (F223/R229).
//
// WHY THIS EXISTS. The K check in group() runs on the WHOLE component, before the
// split. F220's cap then chopped that component into ⌈n/maxMembers⌉ chunks without
// re-checking K, so any n ≡ 1 (mod maxMembers) produced a 1-member tail:
//
//	n=32  → [32]             ok
//	n=33  → [32, 1]          <-- 1-member tail
//	n=34  → [32, 2]          ok
//	n=65  → [32, 32, 1]      <-- 1-member tail
//	n=130 → [32,32,32,32,2]  ok
//
// That tail is not harmless. It is emitted as a real block, so it runs
// compressBlock (a full LLM call) and only then hits commitBlock's `len(members)
// < c.params.K` and is discarded without folding. Two costs, every round, forever:
// the member is never covered (no digest ever includes it, so it stays cold and
// re-enters the eligible set) and one LLM call per round is spent producing a body
// that is thrown away. The tail can never "become" foldable either — its member
// count is fixed by the partition, and nothing merges fragments across blocks
// except a later major(), which requires the fragments to be connected first.
//
// WHY MERGE INTO THE PRECEDING CHUNK (option (a)) RATHER THAN:
//   - borrowing members from the previous chunk to fill the tail up to K
//     (option (b)): also leaves no member uncovered, but it makes the tail a
//     legitimate block that re-partitions ids that were already assigned, so the
//     chunk count changes shape unpredictably and every digest signature shifts;
//   - dropping the tail and recording it (option (c)): contradicts the invariant
//     that no foldable node is left uncovered, and would need a new durable record
//     plus a new recovery path to be safe.
//
// The merge is the smallest change that satisfies both hard requirements: no
// member lost (the union of chunks is still the component — the partition property
// is preserved because the merge only concatenates adjacent, disjoint chunks) and
// no wasted LLM call. Its only cost is that the previous chunk may
// exceed maxMembers by at most K-1 members. That overshoot is bounded and rare
// (one chunk, only when n ≡ 1 mod maxMembers), and it is strictly cheaper than an
// unbounded number of wasted LLM calls plus a permanently uncovered node.
//
// F228/R240 追加4 — the scope of that guarantee, stated honestly: "every emitted
// block now has ≥ K members" holds only while maxMembers ≥ K. When the cap is set
// BELOW K, splitMembers() chops the component into chunks all smaller than K, and
// this function can only rescue the LAST one (it merges one tail into its
// predecessor); every earlier sub-K chunk is still emitted, still pays a full LLM
// call, and is still discarded by commitBlock's K check. That is why
// compactionMaxBlockMembers() now clamps a cap below K up to K — the grouping is
// unchanged for every sane configuration, and the knob can no longer be set to a
// value that reintroduces the F223 discard loop — while this comment no longer
// claims more than the code does.
//
// Ordering: chunks are contiguous ascending slices of an already-sorted member
// list, so concatenation keeps each block sorted. The caller re-sorts nothing.
//
// A component whose split yields ONE sub-K chunk is impossible here: group()
// already dropped components below K, and a single chunk only happens when the
// component fit the cap, i.e. len==n≥K. The len(out) > 1 guard keeps this function
// total anyway, so it can never merge a lone chunk with a nonexistent predecessor.
func mergeSubKTail(chunks [][]int64, k int) [][]int64 {
	if k <= 1 || len(chunks) < 2 {
		return chunks
	}
	last := len(chunks) - 1
	if len(chunks[last]) >= k {
		return chunks
	}
	prev, tail := chunks[last-1], chunks[last]
	merged := make([]int64, 0, len(prev)+len(tail))
	merged = append(merged, prev...)
	merged = append(merged, tail...)
	out := make([][]int64, 0, len(chunks)-1)
	out = append(out, chunks[:last-1]...)
	return append(out, merged)
}

// blockSignature is the change-detection key (§5.3): a hash over the sorted
// member ids + each member's content_version, plus the anchor ids + versions
// (so an anchor's summary/state change also invalidates the cached body). A
// re-compaction whose block matches an existing active digest's signature
// reuses the stored body and skips the LLM entirely.
func blockSignature(b block, contentVer map[int64]int) string {
	h := sha256.New()
	for _, m := range b.Members {
		fmt.Fprintf(h, "m:%d:%d;", m, contentVer[m])
	}
	for _, a := range b.Anchors {
		fmt.Fprintf(h, "a:%d:%d;", a, contentVer[a])
	}
	return hex.EncodeToString(h.Sum(nil))
}

// --- union-find ---

type unionFind struct{ parent map[int64]int64 }

func newUnionFind(set map[int64]bool) *unionFind {
	uf := &unionFind{parent: make(map[int64]int64, len(set))}
	for id := range set {
		uf.parent[id] = id
	}
	return uf
}

func (u *unionFind) find(x int64) int64 {
	for u.parent[x] != x {
		u.parent[x] = u.parent[u.parent[x]]
		x = u.parent[x]
	}
	return x
}

func (u *unionFind) union(a, b int64) {
	ra, rb := u.find(a), u.find(b)
	if ra != rb {
		u.parent[ra] = rb
	}
}

func (u *unionFind) components() map[int64][]int64 {
	out := map[int64][]int64{}
	for id := range u.parent {
		r := u.find(id)
		out[r] = append(out[r], id)
	}
	return out
}

// coldParamsWithMaxMembers is defaultColdParams with F220's MaxMembers resolved
// through the ARTEX_COMPACTION_MAX_BLOCK_MEMBERS knob.
//
// Why this exists as a separate function (F220 follow-up): the knob's resolver
// lives in compaction.go, but coldgraph.go is where the params are consumed. The
// first cut wired the cap's DEFAULT value only, so compactionMaxBlockMembers() had
// no caller — the compiler eliminated it and the env var never reached the binary
// (`grep -c ARTEX_COMPACTION_MAX_BLOCK_MEMBERS artex.exe` was 0). That made the
// documented revert (`=0`) a no-op. This function is the missing call site.
func coldParamsWithMaxMembers() coldParams {
	p := defaultColdParams()
	p.MaxMembers = compactionMaxBlockMembers()
	return p
}
