package db

import "testing"

// F135 回归：OCR Medium 剩下的「真缺陷」里可纯逻辑验证的那几条。
//
// 这里的用例都断言**行为**（返回体积有没有被真正限制住、契约字段描述的是不是
// 真实发生的事），不依赖日志、也不依赖数据库 —— 删掉任何 log 行结果都必须不变。

// mkNode 造一个只带 kind 的节点；截断只读 Kind，其余字段与断言无关。
func f135Node(kind string) FindingAssetNode {
	return FindingAssetNode{Key: kind + "-key", Kind: kind, Label: kind}
}

func f135Nodes(kinds ...string) []FindingAssetNode {
	out := make([]FindingAssetNode, 0, len(kinds))
	for _, k := range kinds {
		out = append(out, f135Node(k))
	}
	return out
}

// OCR 90：truncateFindingAssetTree 的丢弃表只有 endpoint/service，而构树产出的
// 节点种类还有 subdomain/app/ip/root_domain/company/none。单条筛选命中几千个 IP 或
// 几千个子域完全可能 —— 那些节点丢完之后 len(Nodes) 仍大于上限，函数却直接返回。
//
// 修复前：只有 subdomain 节点且 maxNodes=2 时，两个循环各跑一遍都没匹配到，
// 最终 len(Nodes)=5 > 2 —— 上限形同虚设。
// 修复后：len(Nodes) <= maxNodes 恒成立。
func TestF135TruncateHonoursCapForEveryKind(t *testing.T) {
	cases := []struct {
		name  string
		nodes []FindingAssetNode
		max   int
	}{
		{"endpoint 层", f135Nodes("endpoint", "endpoint", "endpoint", "endpoint", "endpoint"), 2},
		{"service 层", f135Nodes("service", "service", "service"), 1},
		{"subdomain 层", f135Nodes("subdomain", "subdomain", "subdomain", "subdomain", "subdomain"), 2},
		{"ip 层", f135Nodes("ip", "ip", "ip", "ip"), 1},
		{"root_domain 层", f135Nodes("root_domain", "root_domain", "root_domain"), 1},
		{"app 层", f135Nodes("app", "app", "app"), 1},
		{"混合层", f135Nodes("endpoint", "service", "subdomain", "ip", "root_domain", "company", "none"), 2},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			tree := &FindingAssetTree{Nodes: tc.nodes}
			truncateFindingAssetTree(tree, tc.max)
			if len(tree.Nodes) > tc.max {
				t.Fatalf("截断后仍有 %d 个节点（上限 %d）：上限没被真正执行，返回给前端的体积不受控",
					len(tree.Nodes), tc.max)
			}
			// 超限时 Truncated 必须为真，否则前端会把偏少的结果当完整结果展示。
			if len(tc.nodes) > tc.max && !tree.Truncated {
				t.Fatalf("丢弃了节点却没置 Truncated：前端无法察觉结果被削减")
			}
		})
	}
}

// 上限只有在「可丢层级丢完」时才能达到。company 与「未关联资产」各自最多一个节点、
// 且都不是可丢弃的细节层（丢掉企业层会让归属信息消失），所以当 maxNodes=1 而两者
// 同时存在时，len(Nodes)=2 是**下界**而不是缺陷。
//
// 这条用例把那个边界钉住：修复不能靠「把顶层也丢掉」来满足上限。
func TestF135TruncateKeepsCompanyAndUnassigned(t *testing.T) {
	tree := &FindingAssetTree{Nodes: f135Nodes("company", "none")}
	truncateFindingAssetTree(tree, 1)
	if len(tree.Nodes) != 2 {
		t.Fatalf("company/未关联资产被丢弃了（剩 %d 个）：这是信息损失，不是截断", len(tree.Nodes))
	}
	if tree.Truncated || len(tree.DroppedKinds) != 0 {
		t.Fatalf("没有任何可丢层级被丢弃，却报告了截断：Truncated=%v DroppedKinds=%v",
			tree.Truncated, tree.DroppedKinds)
	}
}

// DroppedKinds 是对前端的契约字段（「哪些层级被丢弃了」）。旧实现无条件 append
// 两个种类，哪怕该层级一个节点都没有 —— 提示的截断范围与实际不符。
func TestF135TruncateReportsOnlyReallyDroppedKinds(t *testing.T) {
	// 只有 subdomain，且只需要丢它一个：DroppedKinds 必须恰好是 [subdomain]。
	tree := &FindingAssetTree{Nodes: f135Nodes("subdomain", "subdomain", "subdomain")}
	truncateFindingAssetTree(tree, 1)
	if len(tree.DroppedKinds) != 1 || tree.DroppedKinds[0] != "subdomain" {
		t.Fatalf("DroppedKinds=%v，期望 [subdomain]（不该把没丢过的层级也报成已丢弃）", tree.DroppedKinds)
	}
	if !tree.Truncated {
		t.Fatalf("确实丢弃了节点，Truncated 应为 true")
	}

	// 全部层级都存在、上限极小时，丢弃顺序必须自底向上。
	tree = &FindingAssetTree{Nodes: f135Nodes("endpoint", "service", "subdomain", "ip")}
	truncateFindingAssetTree(tree, 1)
	want := []string{"endpoint", "service", "subdomain"}
	if len(tree.DroppedKinds) != len(want) {
		t.Fatalf("DroppedKinds=%v，期望 %v", tree.DroppedKinds, want)
	}
	for i := range want {
		if tree.DroppedKinds[i] != want[i] {
			t.Fatalf("DroppedKinds=%v，期望 %v（顺序必须自底向上）", tree.DroppedKinds, want)
		}
	}
}

// 未超限时截断必须是彻底的 no-op：不能改动节点、不能置 Truncated、不能报 DroppedKinds。
// maxNodes<=0 是 applyAssetScope 的解析路径（解析时必须不截断），同样不许动。
func TestF135TruncateIsNoopUnderCap(t *testing.T) {
	nodes := f135Nodes("endpoint", "service", "subdomain")
	for _, max := range []int{3, 10, 0, -1} {
		tree := &FindingAssetTree{Nodes: append([]FindingAssetNode(nil), nodes...)}
		truncateFindingAssetTree(tree, max)
		if len(tree.Nodes) != len(nodes) {
			t.Fatalf("maxNodes=%d：不该丢节点，剩 %d 个", max, len(tree.Nodes))
		}
		if tree.Truncated || len(tree.DroppedKinds) != 0 {
			t.Fatalf("maxNodes=%d：未超限却报告截断（Truncated=%v DroppedKinds=%v）",
				max, tree.Truncated, tree.DroppedKinds)
		}
	}
}
