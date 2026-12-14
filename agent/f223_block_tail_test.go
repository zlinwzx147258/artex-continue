package agent

import (
	"strconv"
	"testing"
)

// F223 / R229：MaxMembers 边界的末块 K 检查。
//
// 缺陷（冷摘要 §3① 的 K=2 与 F220 的 MaxMembers=32 相交处）：
//
//	n=33 → splitMembers 给出 [32, 1]
//
// 那个 1 成员的末块会：① 先花一次 LLM（compaction.go compressBlock），
// ② 再被 commitBlock 的 `len(members) < K` 丢弃（compaction.go:1115）——
// 于是该成员【永久未覆盖】（没人再来折叠它），且【每轮白付一次 LLM】，
// 而 coldgraph.go 里 splitMembers 的注释还声称"丢弃尾部会让成员永久未覆盖，
// 这正是本函数要保的性质"——注释与实现直接矛盾。
//
// 测试为什么没抓到：TestF220OversizedComponentSplitIsAPartition 用 41 成员
// （尾 9 ≥ K），`len(b.Members) < 2` 那条断言从不会触发。n=33 被回避了。
//
// 本测试覆盖 n=32 / 33 / 34 / 65 / 130 —— 边界两侧 + 两个末块阈值。
func TestF223BlockTailNeverBelowKAndNoMemberLost(t *testing.T) {
	const cap = 32 // defaultCompactionMaxBlockMembers
	const k = 2    // coldParams.K

	for _, n := range []int{32, 33, 34, 65, 130} {
		n := n
		t.Run(sizeName(n), func(t *testing.T) {
			// 生产形状：一个 exhausted hub（100）下挂 n 个冷 fact。hub 不在冷集合里，
			// 所以它只作锚点；规则②把共享父节点的孤立叶子收成 ONE 个 n 成员分量。
			nodes := []cgNode{intent(100, "exhausted")}
			edges := []cgEdge{}
			set := map[int64]bool{}
			for id := int64(101); id < int64(101+n); id++ {
				nodes = append(nodes, fact(id))
				edges = append(edges, yields(100, id))
				set[id] = true
			}
			g := newColdGraph(nodes, edges)
			p := coldParams{R: 6, K: k, MaxMembers: cap}
			blocks := g.group(set, p)

			// --- 不变量 1：分区（不丢节点、不重复覆盖）---
			seen := map[int64]int{}
			for _, b := range blocks {
				for _, m := range b.Members {
					seen[m]++
				}
			}
			if len(seen) != n {
				t.Fatalf("n=%d: %d 个不同成员，期望 %d —— 有节点被丢了", n, len(seen), n)
			}
			for id := int64(101); id < int64(101+n); id++ {
				if seen[id] != 1 {
					t.Fatalf("n=%d: 成员 %d 覆盖 %d 次（期望恰好 1 次）—— 永久未覆盖或重复折叠", n, id, seen[id])
				}
			}

			// --- 不变量 2：每个块 ≥ K（这是缺陷本身；RED 时 n=33/65 的末块是 1）---
			for _, b := range blocks {
				if len(b.Members) < k {
					t.Fatalf("n=%d: 块 %v 只有 %d 个成员 < K=%d —— "+
						"它会先花一次 LLM 再被 commitBlock 丢弃，该成员永久未覆盖且每轮白付调用",
						n, b.Members, len(b.Members), k)
				}
			}

			// --- 不变量 3：成员有序（并入前块不得打乱顺序）---
			for _, b := range blocks {
				for i := 1; i < len(b.Members); i++ {
					if b.Members[i-1] >= b.Members[i] {
						t.Fatalf("n=%d: 块内成员未排序: %v", n, b.Members)
					}
				}
			}

			// --- 期望的块形状（末块不足 K 时并入前一块，允许超 cap 至多 K-1 个）---
			got := make([]int, 0, len(blocks))
			for _, b := range blocks {
				got = append(got, len(b.Members))
			}
			want := map[int][]int{
				32:  {32},
				33:  {33}, // 32+1 → 并入前块（超 cap 1），不丢成员
				34:  {32, 2},
				65:  {32, 33}, // 32+32+1 → 末 1 并入前块
				130: {32, 32, 32, 32, 2},
			}[n]
			if len(got) != len(want) {
				t.Fatalf("n=%d: 块数为 %v，期望 %v", n, got, want)
			}
			for i := range want {
				if got[i] != want[i] {
					t.Fatalf("n=%d: 块形状 %v，期望 %v（末块不足 K 必须并入前块）", n, got, want)
				}
			}
		})
	}
}

func sizeName(n int) string {
	switch n {
	case 32:
		return "n=MaxMembers(32)"
	case 33:
		return "n=MaxMembers+1(33)_RED_case"
	case 65:
		return "n=2*MaxMembers+1(65)_RED_case"
	default:
		return "n=" + strconv.Itoa(n)
	}
}

// F223：splitMembers 本身只做纯切分（它看不到 K）。这里把"纯切分会产出 <K 末块、
// 因此调用方必须合并"这一事实钉住，避免以后有人把合并逻辑从 group() 里悄悄删掉
// 却又让 splitMembers 的注释继续声称"尾部不会丢成员"。
func TestF223SplitMembersAloneWouldDropSubKChunk(t *testing.T) {
	members := make([]int64, 0, 33)
	for id := int64(1); id <= 33; id++ {
		members = append(members, id)
	}
	chunks := splitMembers(members, 32)
	if len(chunks) != 2 || len(chunks[0]) != 32 || len(chunks[1]) != 1 {
		t.Fatalf("splitMembers(33, 32) = %v，期望 [32 1] —— "+
			"这正是缺陷形状：末块 1 < K=2，必须由 group() 合并", chunks)
	}
	// 且切分本身仍然是完整分区（合并的责任在调用方，不在切分）。
	total := 0
	for _, c := range chunks {
		total += len(c)
	}
	if total != 33 {
		t.Fatalf("splitMembers 丢成员: 合计 %d，期望 33", total)
	}
}

// F223：穷举 n=2..200，任何 n 都不得产出 <K 的块。
//
// 单点用例会漏掉其它余数（n=33/65 只是 n≡1 mod 32 的两个样本；n=97/129/161 同理）。
// 这里把"末块不足 K 必须并入前块"的规则在整个范围内钉死，也顺带证明并入后
// 成员仍然恰好覆盖一次（不丢节点）。
func TestF223NoBlockBelowKForAnyComponentSize(t *testing.T) {
	const cap = 32
	const k = 2
	for n := k; n <= 200; n++ {
		nodes := []cgNode{intent(1000, "exhausted")}
		edges := []cgEdge{}
		set := map[int64]bool{}
		for id := int64(1001); id < int64(1001+n); id++ {
			nodes = append(nodes, fact(id))
			edges = append(edges, yields(1000, id))
			set[id] = true
		}
		g := newColdGraph(nodes, edges)
		blocks := g.group(set, coldParams{R: 6, K: k, MaxMembers: cap})

		seen := map[int64]int{}
		for _, b := range blocks {
			if len(b.Members) < k {
				t.Fatalf("n=%d: 块 %v 成员数 %d < K=%d —— 会被 commitBlock 丢弃，"+
					"该成员永久未覆盖且每轮白付一次 LLM", n, b.Members, len(b.Members), k)
			}
			// 并入前块会让最后一个块最多超出 cap (K-1) 个 —— 这是选定的代价，
			// 但绝不允许无界超出。
			if len(b.Members) > cap+k-1 {
				t.Fatalf("n=%d: 块 %d 成员超 cap 过多（cap=%d, 允许 ≤%d）",
					n, len(b.Members), cap, cap+k-1)
			}
			for _, m := range b.Members {
				seen[m]++
			}
		}
		if len(seen) != n {
			t.Fatalf("n=%d: 覆盖 %d 个成员，期望 %d —— 节点被丢", n, len(seen), n)
		}
		for id := int64(1001); id < int64(1001+n); id++ {
			if seen[id] != 1 {
				t.Fatalf("n=%d: 成员 %d 覆盖 %d 次，期望 1", n, id, seen[id])
			}
		}
	}
}

// F223：合并后的块必须能通过 commitBlock 的 K 门槛 —— 那才是真正的丢弃点
// （compaction.go 的 `if len(members) < c.params.K { return false }`）。
//
// 这里用 K 的一般值再证一次：K 不只是 2，K=2/3/5 下规则都必须成立。
func TestF223MergedBlockClearsCommitKGate(t *testing.T) {
	const cap = 10
	for _, k := range []int{2, 3, 5} {
		for _, n := range []int{cap + 1, cap + k - 1, 2*cap + 1, 3*cap + 1} {
			nodes := []cgNode{intent(2000, "exhausted")}
			edges := []cgEdge{}
			set := map[int64]bool{}
			for id := int64(2001); id < int64(2001+n); id++ {
				nodes = append(nodes, fact(id))
				edges = append(edges, yields(2000, id))
				set[id] = true
			}
			g := newColdGraph(nodes, edges)
			blocks := g.group(set, coldParams{R: 6, K: k, MaxMembers: cap})
			for _, b := range blocks {
				// 这正是 commitBlock 的判据（revive 之外唯一的按尺寸拒绝路径）。
				if len(b.Members) < k {
					t.Fatalf("cap=%d K=%d n=%d: 块 %v 会被 commitBlock 丢弃",
						cap, k, n, b.Members)
				}
			}
		}
	}
}
