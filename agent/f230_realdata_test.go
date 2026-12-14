package agent

// F230 · S10 measured on REAL production graphs (R243's three datasets).
//
// The measurements here are the acceptance evidence for F230, so they run against
// exported production exploration graphs rather than synthetic shapes. Point
// ARTEX_F230_REALDATA at a directory holding the exports; without it the test
// skips (a green suite must not depend on data that only exists on this box).
//
// Export format (read-only SELECT, one file per exploration):
//
//	<dir>/x{exp}_nodes.csv   id|kind|state|content_version|cold_since_round
//	<dir>/x{exp}_edges.csv   src_id|dst_id|rel
//
// Every measurement has TWO arms, both driving the production code paths:
//
//	RED   (baseline)  pre-F230 = one id-sorted list per component cut at the cap.
//	                  Built from group() with MaxMembers=0 (one block per component,
//	                  the documented pre-F220 contract) then f230BaselinePartition.
//	GREEN (S10)       group() as shipped, i.e. community partition + per-community
//	                  mergeSubKTail through partitionComponent.
//
// The baseline is derived from the SAME union-find components, so the comparison
// isolates the partition and nothing else.

import (
	"bufio"
	"os"
	"path/filepath"
	"sort"
	"strconv"
	"strings"
	"testing"
)

type f230Dataset struct {
	name  string
	nodes string
	edges string
	round int64
}

func f230LoadGraph(t *testing.T, dir, nodesFile, edgesFile string) *coldGraph {
	t.Helper()
	var nodes []cgNode
	var edges []cgEdge
	read := func(name string, fn func([]string)) {
		f, err := os.Open(filepath.Join(dir, name))
		if err != nil {
			t.Fatalf("open %s: %v", name, err)
		}
		defer f.Close()
		sc := bufio.NewScanner(f)
		sc.Buffer(make([]byte, 1<<20), 1<<20)
		for sc.Scan() {
			line := strings.TrimSpace(sc.Text())
			if line == "" || line == "SET" {
				continue
			}
			fn(strings.Split(line, "|"))
		}
		if err := sc.Err(); err != nil {
			t.Fatalf("scan %s: %v", name, err)
		}
	}
	var cvers map[int64]int
	read(nodesFile, func(p []string) {
		if len(p) < 3 {
			return
		}
		id, err := strconv.ParseInt(p[0], 10, 64)
		if err != nil {
			return
		}
		nodes = append(nodes, cgNode{ID: id, Kind: p[1], State: p[2]})
		if cvers == nil {
			cvers = map[int64]int{}
		}
		if len(p) > 3 {
			if cv, err := strconv.Atoi(p[3]); err == nil {
				cvers[id] = cv
			}
		}
	})
	read(edgesFile, func(p []string) {
		if len(p) < 3 {
			return
		}
		a, err1 := strconv.ParseInt(p[0], 10, 64)
		b, err2 := strconv.ParseInt(p[1], 10, 64)
		if err1 != nil || err2 != nil {
			return
		}
		edges = append(edges, cgEdge{From: a, Rel: p[2], To: b})
	})
	g := newColdGraph(nodes, edges)
	f230Cvers = cvers
	return g
}

// f230Cvers backs blockSignature in these measurements. It is per-graph; the tests
// are serial, and it is only read (never written) while a dataset is measured.
var f230Cvers map[int64]int

// f230Realdata returns the datasets when ARTEX_F230_REALDATA is set.
func f230Realdata(t *testing.T) (string, []f230Dataset) {
	dir := strings.TrimSpace(os.Getenv("ARTEX_F230_REALDATA"))
	if dir == "" {
		t.Skip("ARTEX_F230_REALDATA not set — real-production-graph measurements skipped")
	}
	return dir, []f230Dataset{
		{name: "exp14", nodes: "x14_nodes.csv", edges: "x14_edges.csv", round: f230RoundFromEnv("F230_ROUND_14", 1485)},
		{name: "exp12", nodes: "x12_nodes.csv", edges: "x12_edges.csv", round: f230RoundFromEnv("F230_ROUND_12", 1275)},
		{name: "exp15", nodes: "x15_nodes.csv", edges: "x15_edges.csv", round: f230RoundFromEnv("F230_ROUND_15", 1078)},
	}
}

func f230RoundFromEnv(k string, def int64) int64 {
	if v := strings.TrimSpace(os.Getenv(k)); v != "" {
		if n, err := strconv.ParseInt(v, 10, 64); err == nil {
			return n
		}
	}
	return def
}

// f230Arms evaluates both arms on one eligible set and returns their blocks.
func f230Arms(g *coldGraph, elig map[int64]bool, p coldParams) (red, green [][]int64, comps [][]int64) {
	comps = f230Components(g, elig, p)
	for _, c := range comps {
		red = append(red, f230BaselinePartition(c, p)...)
	}
	sort.Slice(red, func(i, j int) bool { return red[i][0] < red[j][0] })
	for _, b := range g.group(elig, p) {
		green = append(green, b.Members)
	}
	return red, green, comps
}

func f230Sigs(blocks [][]int64) map[string]bool {
	out := make(map[string]bool, len(blocks))
	for _, m := range blocks {
		out[blockSignature(block{Members: m}, f230Cvers)] = true
	}
	return out
}

func f230MaxSize(blocks [][]int64) int {
	m := 0
	for _, b := range blocks {
		if len(b) > m {
			m = len(b)
		}
	}
	return m
}

func f230SubK(blocks [][]int64, k int) int {
	n := 0
	for _, b := range blocks {
		if len(b) < k {
			n++
		}
	}
	return n
}

// f230Retention is the share of eligible-induced causal edges whose two ends land
// in the same block (R243 metric C).
func f230Retention(g *coldGraph, elig map[int64]bool, blocks [][]int64) (same, total int) {
	blockOf := make(map[int64]int, len(elig))
	for i, b := range blocks {
		for _, m := range b {
			blockOf[m] = i
		}
	}
	for from := range elig {
		for _, to := range g.children[from] {
			if !elig[to] {
				continue
			}
			total++
			if a, ok1 := blockOf[from]; ok1 {
				if b, ok2 := blockOf[to]; ok2 && a == b {
					same++
				}
			}
		}
	}
	return same, total
}

// f230Xorshift is R243's deterministic sampler (xorshift64), so sampling is
// reproducible run to run and dataset to dataset.
type f230Xorshift struct{ s uint64 }

func (r *f230Xorshift) next(n int) int {
	r.s ^= r.s << 13
	r.s ^= r.s >> 7
	r.s ^= r.s << 17
	return int(r.s % uint64(n))
}

// f230Churn is R243 metric A: sample one member, remove it from the eligible set,
// re-group, and count how many of the arm's own signatures disappeared.
func f230Churn(g *coldGraph, elig map[int64]bool, p coldParams, red bool, ids []int64, n int) (avg, p99 float64, max int) {
	var blocks [][]int64
	comps := f230Components(g, elig, p)
	if red {
		for _, c := range comps {
			blocks = append(blocks, f230BaselinePartition(c, p)...)
		}
	} else {
		for _, b := range g.group(elig, p) {
			blocks = append(blocks, b.Members)
		}
	}
	base := f230Sigs(blocks)
	rng := &f230Xorshift{s: 88172645463325252}
	vals := make([]int, 0, n)
	sum := 0
	for i := 0; i < n; i++ {
		victim := ids[rng.next(len(ids))]
		e2 := make(map[int64]bool, len(elig))
		for id := range elig {
			e2[id] = true
		}
		delete(e2, victim)

		var bs [][]int64
		if red {
			for _, c := range f230Components(g, e2, p) {
				if len(c) < p.K {
					continue
				}
				bs = append(bs, f230BaselinePartition(c, p)...)
			}
		} else {
			for _, b := range g.group(e2, p) {
				bs = append(bs, b.Members)
			}
		}
		post := f230Sigs(bs)
		c := 0
		for sig := range base {
			if !post[sig] {
				c++
			}
		}
		vals = append(vals, c)
		sum += c
		if c > max {
			max = c
		}
	}
	sort.Ints(vals)
	return float64(sum) / float64(n), float64(vals[len(vals)*99/100]), max
}

// f230Decompose attributes each changed signature to victim / compSplit / slice
// (R243's causal split), so the report can show WHERE the gain comes from rather
// than only the aggregate.
func f230Decompose(g *coldGraph, elig map[int64]bool, p coldParams, ids []int64, n int) (perEvent [3]float64) {
	comps := f230Components(g, elig, p)
	compIdx := map[int64]int{}
	var blocks [][]int64
	for ci, c := range comps {
		for _, m := range c {
			compIdx[m] = ci
		}
		blocks = append(blocks, f230BaselinePartition(c, p)...)
	}
	rng := &f230Xorshift{s: 0xDEADBEEFCAFEBABE}
	var victim, compSplit, slice float64
	for i := 0; i < n; i++ {
		v := ids[rng.next(len(ids))]
		e2 := make(map[int64]bool, len(elig))
		for id := range elig {
			e2[id] = true
		}
		delete(e2, v)

		comps2 := f230Components(g, e2, p)
		compIdx2 := map[int64]int{}
		var bs [][]int64
		for ci, c := range comps2 {
			for _, m := range c {
				compIdx2[m] = ci
			}
			bs = append(bs, f230BaselinePartition(c, p)...)
		}
		post := f230Sigs(bs)
		for _, b := range blocks {
			sig := blockSignature(block{Members: b}, f230Cvers)
			if post[sig] {
				continue
			}
			hit := false
			for _, m := range b {
				if m == v {
					hit = true
					break
				}
			}
			if hit {
				victim++
				continue
			}
			c0, ok0 := compIdx[b[0]]
			c1, ok1 := compIdx2[b[0]]
			if ok0 && ok1 && c0 != c1 {
				compSplit++
			} else if ok1 {
				slice++
			}
		}
	}
	return [3]float64{victim / float64(n), compSplit / float64(n), slice / float64(n)}
}

// f230Replay models the real compaction loop over the REAL cold_since timeline: the
// active digest set persists between rounds and a round pays one LLM call per
// desired signature that has no active digest yet.
func f230Replay(g *coldGraph, structCold map[int64]bool, stamps map[int64]*int64, p coldParams, from, to, step int64, red bool) (calls, supers int) {
	active := map[string]bool{}
	for r := from; r <= to; r += step {
		elig := g.eligibleCold(structCold, stamps, r, p)
		if len(elig) == 0 {
			continue
		}
		desired := map[string]bool{}
		if red {
			for _, c := range f230Components(g, elig, p) {
				for _, m := range f230BaselinePartition(c, p) {
					desired[blockSignature(block{Members: m}, f230Cvers)] = true
				}
			}
		} else {
			for _, b := range g.group(elig, p) {
				desired[blockSignature(b, f230Cvers)] = true
			}
		}
		for sig := range desired {
			if !active[sig] {
				calls++
			}
		}
		for sig := range active {
			if !desired[sig] {
				supers++
			}
		}
		active = desired
	}
	return calls, supers
}

// f230RevivalStorm is R243's T4: 20 consecutive single-member revivals in steady
// state (remove one member, re-group, restore), cumulative LLM calls.
func f230RevivalStorm(g *coldGraph, elig map[int64]bool, p coldParams, ids []int64, red bool, n int) int {
	group := func(set map[int64]bool) map[string]bool {
		out := map[string]bool{}
		if red {
			for _, c := range f230Components(g, set, p) {
				for _, m := range f230BaselinePartition(c, p) {
					out[blockSignature(block{Members: m}, f230Cvers)] = true
				}
			}
			return out
		}
		for _, b := range g.group(set, p) {
			out[blockSignature(b, f230Cvers)] = true
		}
		return out
	}
	e := make(map[int64]bool, len(elig))
	for id := range elig {
		e[id] = true
	}
	active := group(e)
	calls := 0
	rng := &f230Xorshift{s: 88172645463325252}
	victims := make([]int64, 0, n)
	for i := 0; i < n; i++ {
		victims = append(victims, ids[rng.next(len(ids))])
	}
	for _, v := range victims {
		delete(e, v)
		desired := group(e)
		for sig := range desired {
			if !active[sig] {
				calls++
			}
		}
		active = desired
		e[v] = true
	}
	return calls
}

// f230Stamps reads cold_since_round out of an exported node file.
func f230Stamps(t *testing.T, dir, nodesFile string) (map[int64]*int64, map[int64]int) {
	t.Helper()
	f, err := os.Open(filepath.Join(dir, nodesFile))
	if err != nil {
		t.Fatalf("open %s: %v", nodesFile, err)
	}
	defer f.Close()
	stamps := map[int64]*int64{}
	cvers := map[int64]int{}
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 1<<20), 1<<20)
	for sc.Scan() {
		line := strings.TrimSpace(sc.Text())
		if line == "" || line == "SET" {
			continue
		}
		p := strings.Split(line, "|")
		if len(p) < 5 {
			continue
		}
		id, err := strconv.ParseInt(p[0], 10, 64)
		if err != nil {
			continue
		}
		if cv, err := strconv.Atoi(p[3]); err == nil {
			cvers[id] = cv
		}
		cs, err := strconv.ParseInt(p[4], 10, 64)
		if err != nil || cs < 0 {
			continue
		}
		v := cs
		stamps[id] = &v
	}
	return stamps, cvers
}

// TestF230RealDataGain is the acceptance measurement: A (signature drift), B (cap),
// C (edge retention), sub-K, and the LLM replay (steady state + revival storm),
// baseline vs S10, on R243's three real datasets.
func TestF230RealDataGain(t *testing.T) {
	dir, sets := f230Realdata(t)
	p := coldParams{R: 6, K: 2, MaxMembers: 32}
	var report []string
	for _, ds := range sets {
		g := f230LoadGraph(t, dir, ds.nodes, ds.edges)
		stamps, cvers := f230Stamps(t, dir, ds.nodes)
		f230Cvers = cvers
		hot := g.hotSet()
		structCold := g.structuralCold(hot)
		elig := g.eligibleCold(structCold, stamps, ds.round, p)
		if len(elig) == 0 {
			t.Fatalf("%s: empty eligible set — wrong round (%d) for this export", ds.name, ds.round)
		}
		ids := make([]int64, 0, len(elig))
		for id := range elig {
			ids = append(ids, id)
		}
		sort.Slice(ids, func(i, j int) bool { return ids[i] < ids[j] })

		comps := f230Components(g, elig, p)
		over, overMembers := 0, 0
		for _, c := range comps {
			if len(c) > p.MaxMembers {
				over++
				overMembers += len(c)
			}
		}

		red, green, _ := f230Arms(g, elig, p)

		// B: the cap must not regress vs the baseline bound.
		if mx := f230MaxSize(green); mx > p.MaxMembers+p.K-1 {
			t.Fatalf("%s: S10 maxSize=%d exceeds Cap+(K-1)=%d", ds.name, mx, p.MaxMembers+p.K-1)
		}
		// guard ①: no sub-K block in S10 (the baseline emits none either).
		if n := f230SubK(green, p.K); n != 0 {
			t.Fatalf("%s: S10 emitted %d sub-K block(s)", ds.name, n)
		}
		// partition integrity. NOTE: group() legitimately skips components below K
		// (§3① degenerate singletons), so the covered set is the union of components
		// with ≥K members — NOT the whole eligible set. Compare against exactly that.
		foldable := map[int64]bool{}
		for _, c := range comps {
			if len(c) < p.K {
				continue
			}
			for _, m := range c {
				foldable[m] = true
			}
		}
		seen := map[int64]int{}
		for _, b := range green {
			for _, m := range b {
				seen[m]++
			}
		}
		if len(seen) != len(foldable) {
			t.Fatalf("%s: S10 covers %d members, foldable component members = %d",
				ds.name, len(seen), len(foldable))
		}
		for id := range foldable {
			if seen[id] != 1 {
				t.Fatalf("%s: member %d covered %d times", ds.name, id, seen[id])
			}
		}

		// C: edge retention must not regress.
		rSame, rTot := f230Retention(g, elig, red)
		gSame, gTot := f230Retention(g, elig, green)
		rKeep := 100 * float64(rSame) / float64(rTot)
		gKeep := 100 * float64(gSame) / float64(gTot)
		if gKeep < rKeep {
			t.Fatalf("%s: edge retention REGRESSED %.1f%% -> %.1f%%", ds.name, rKeep, gKeep)
		}

		// A: churn.
		const N = 40
		rAvg, rP99, rMax := f230Churn(g, elig, p, true, ids, N)
		gAvg, gP99, gMax := f230Churn(g, elig, p, false, ids, N)
		// RED/GREEN ①: S10 must actually remove drift, not merely match it. R243
		// measured −75/−82/−85%; requiring at least HALF leaves ample margin for
		// sampling noise while still failing outright if the community partition is
		// reverted (that revert makes the two arms identical, ratio 1.0).
		if rAvg > 0 && gAvg > rAvg*0.5 {
			t.Fatalf("%s: S10 churn %.2f is not materially below baseline %.2f "+
				"(want ≤50%% of baseline)", ds.name, gAvg, rAvg)
		}
		// RED/GREEN ⑤: edge retention must not regress — checked above.
		// RED/GREEN ③: cap bound — checked above.

		// LLM: steady-state replay + revival storm.
		last := ds.round
		rCalls, rSup := f230Replay(g, structCold, stamps, p, 200, last, 25, true)
		gCalls, gSup := f230Replay(g, structCold, stamps, p, 200, last, 25, false)
		rStorm := f230RevivalStorm(g, elig, p, ids, true, 20)
		gStorm := f230RevivalStorm(g, elig, p, ids, false, 20)

		report = append(report, "")
		report = append(report, "=== "+ds.name+" (round "+strconv.FormatInt(ds.round, 10)+") ===")
		report = append(report, "eligible="+strconv.Itoa(len(elig))+
			" components="+strconv.Itoa(len(comps))+
			" oversized(>"+strconv.Itoa(p.MaxMembers)+")="+strconv.Itoa(over)+
			" covering="+strconv.Itoa(overMembers)+
			" ("+strconv.FormatFloat(100*float64(overMembers)/float64(len(elig)), 'f', 1, 64)+"%)")
		report = append(report, "A  churn avg/p99/max: baseline "+
			strconv.FormatFloat(rAvg, 'f', 2, 64)+"/"+strconv.FormatFloat(rP99, 'f', 0, 64)+"/"+strconv.Itoa(rMax)+
			"   S10 "+strconv.FormatFloat(gAvg, 'f', 2, 64)+"/"+strconv.FormatFloat(gP99, 'f', 0, 64)+"/"+strconv.Itoa(gMax)+
			"   delta "+strconv.FormatFloat(100*(gAvg-rAvg)/rAvg, 'f', 1, 64)+"%")
		report = append(report, "B  maxSize: baseline "+strconv.Itoa(f230MaxSize(red))+" S10 "+strconv.Itoa(f230MaxSize(green))+
			"  blocks "+strconv.Itoa(len(red))+" -> "+strconv.Itoa(len(green))+
			"  subK "+strconv.Itoa(f230SubK(red, p.K))+" -> "+strconv.Itoa(f230SubK(green, p.K)))
		report = append(report, "C  edgeKeep: baseline "+strconv.FormatFloat(rKeep, 'f', 1, 64)+"% -> S10 "+
			strconv.FormatFloat(gKeep, 'f', 1, 64)+"%")
		report = append(report, "LLM steady: baseline "+strconv.Itoa(rCalls)+" -> S10 "+strconv.Itoa(gCalls)+
			" ("+strconv.FormatFloat(100*float64(gCalls-rCalls)/float64(rCalls), 'f', 1, 64)+"%)"+
			"  supersedes "+strconv.Itoa(rSup)+" -> "+strconv.Itoa(gSup))
		report = append(report, "LLM storm:  baseline "+strconv.Itoa(rStorm)+" -> S10 "+strconv.Itoa(gStorm)+
			" ("+strconv.FormatFloat(100*float64(gStorm-rStorm)/float64(rStorm), 'f', 1, 64)+"%)")
		d := f230Decompose(g, elig, p, ids, N)
		report = append(report, "decompose (per churn event): victim "+strconv.FormatFloat(d[0], 'f', 2, 64)+
			" compSplit "+strconv.FormatFloat(d[1], 'f', 2, 64)+
			" slice "+strconv.FormatFloat(d[2], 'f', 2, 64))
	}
	for _, line := range report {
		t.Log(line)
	}
}

// TestF230RealDataCapDisabledUnchanged is guard ② on the REAL graphs: with
// ARTEX_COMPACTION_MAX_BLOCK_MEMBERS=0 the grouping must be byte-identical to the
// pre-F220 algorithm, block by block and member by member. Synthetic shapes cannot
// prove this — the production eligible sets are what the documented revert actually
// runs on.
//
// The oracle is f230PreF230Group, an independent re-implementation of the pre-F230
// code (see f230_s10_test.go), so agreement is evidence rather than a tautology.
func TestF230RealDataCapDisabledUnchanged(t *testing.T) {
	dir, sets := f230Realdata(t)
	p := coldParams{R: 6, K: 2, MaxMembers: 0}
	for _, ds := range sets {
		g := f230LoadGraph(t, dir, ds.nodes, ds.edges)
		stamps, cvers := f230Stamps(t, dir, ds.nodes)
		f230Cvers = cvers
		elig := g.eligibleCold(g.structuralCold(g.hotSet()), stamps, ds.round, p)
		if len(elig) == 0 {
			t.Fatalf("%s: empty eligible set", ds.name)
		}
		got := g.group(elig, p)
		want := f230PreF230Group(g, elig, p)
		if len(got) != len(want) {
			t.Fatalf("%s: cap disabled → %d blocks, pre-F220 gives %d", ds.name, len(got), len(want))
		}
		for i := range want {
			if len(got[i].Members) != len(want[i].Members) {
				t.Fatalf("%s: block %d has %d members, pre-F220 %d",
					ds.name, i, len(got[i].Members), len(want[i].Members))
			}
			for j := range want[i].Members {
				if got[i].Members[j] != want[i].Members[j] {
					t.Fatalf("%s: block %d member %d = %d, pre-F220 %d",
						ds.name, i, j, got[i].Members[j], want[i].Members[j])
				}
			}
			if len(got[i].Anchors) != len(want[i].Anchors) {
				t.Fatalf("%s: block %d has %d anchors, pre-F220 %d",
					ds.name, i, len(got[i].Anchors), len(want[i].Anchors))
			}
			for j := range want[i].Anchors {
				if got[i].Anchors[j] != want[i].Anchors[j] {
					t.Fatalf("%s: block %d anchor %d = %d, pre-F220 %d",
						ds.name, i, j, got[i].Anchors[j], want[i].Anchors[j])
				}
			}
		}
		t.Logf("%s: cap disabled → %d blocks, byte-identical to pre-F220 (members + anchors)",
			ds.name, len(got))
	}
}
