package agent

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/norma/llm"
	actool "github.com/Autumn-27/norma/tool"
)

// errF88Members stands in for the DB error DigestMembers returns when the member
// list cannot be read.
var errF88Members = errors.New("f88: member list unavailable")

// =============================================================================
// F88 · 揭穿「只加日志 ≠ 真修复」：三条 fail-open 的触发路径对照测试
//
// 每个测试都直接注入触发条件（而不是观察日志），断言**失败语义是否真的变了**。
// 修复前这些断言全部失败，注释里给出了修复前的观测值。
// =============================================================================

// unstrippableSchemaTool 的 InputSchema 里放了 json.Marshal 不支持的 Go 值
// （func），于是 finding_workflow.go 里「序列化 schema」这一步必然失败。它模拟的
// 触发条件是「工具 schema 剥离失败」：schema 可能来自 DB 覆写或第三方 MCP 工具。
// 用 func 而不是 panic：原代码对 panic 没有保护，而 marshal 失败是有错误返回的路径。
type unstrippableSchemaTool struct{ actool.CoreTool }

func (u unstrippableSchemaTool) InputSchema() map[string]any {
	return map[string]any{
		"type":       "object",
		"properties": map[string]any{"broken": func() {}},
	}
}

// TestF88FindingWorkflowStripsBindingParamsOnSchemaFailure 锁定 M-1。
//
// 修复前：marshal 失败只 log + break，工具被原样 append 进 out，`traffic_refs` /
// `evidence_hint_id` **仍在交给模型的 schema 里** —— 开关关闭时「不暴露这两个参数」
// 的契约（docs/漏洞流量证据.md：「关闭时隐藏自动绑定参数和补绑工具」）被违反，即
// fail-open。修复后：剥离失败 → 该工具不装配（fail-closed），其余工具 schema 必须干净。
func TestF88FindingWorkflowStripsBindingParamsOnSchemaFailure(t *testing.T) {
	oldPolicy := FindingTrafficBindingEnabled
	t.Cleanup(func() { FindingTrafficBindingEnabled = oldPolicy })
	FindingTrafficBindingEnabled = func() bool { return false } // 开关关闭

	ts := NewToolSet(nil, "fixture")
	out, _ := findingWorkflowTools("reporter", []actool.CoreTool{
		ts.addFinding(),
		unstrippableSchemaTool{CoreTool: ts.addFinding()},
		ts.addHint(),
	})

	// 修复前此处 len(out)==3（坏工具照样 append），且它的 schema 仍带两个参数。
	if len(out) != 2 {
		t.Fatalf("剥离失败的工具必须被剔除（不暴露 > 暴露错误 schema），got %d 个工具", len(out))
	}
	for _, tool := range out {
		if tool.Name() == "bind_finding_traffic" {
			t.Fatalf("开关关闭时不应出现 bind_finding_traffic")
		}
		raw, err := json.Marshal(tool.InputSchema())
		if err != nil {
			t.Fatalf("%s: 交给模型的 schema 不可序列化（坏 schema 漏到了模型侧）: %v", tool.Name(), err)
		}
		var schema map[string]any
		if err := json.Unmarshal(raw, &schema); err != nil {
			t.Fatal(err)
		}
		props, _ := schema["properties"].(map[string]any)
		for _, leaked := range []string{"traffic_refs", "evidence_hint_id"} {
			if props[leaked] != nil {
				t.Fatalf("%s: 开关关闭但 %s 仍暴露给模型（fail-open）: %s", tool.Name(), leaked, raw)
			}
		}
		if req, _ := schema["required"].([]any); len(req) > 0 {
			for _, r := range req {
				if r == "traffic_refs" || r == "evidence_hint_id" {
					t.Fatalf("%s: %v 仍在 required 里", tool.Name(), r)
				}
			}
		}
		// 嵌套 hints.items 也必须被剥离（stripTrafficParameters 递归）。
		if tool.Name() == "add_hint" {
			items, _ := props["hints"].(map[string]any)
			iprops, _ := items["items"].(map[string]any)
			ip, _ := iprops["properties"].(map[string]any)
			if ip["traffic_refs"] != nil {
				t.Fatalf("add_hint: 嵌套 traffic_refs 未剥离")
			}
		}
	}
}

// TestF88FindingWorkflowKeepsAllToolsWhenSchemaStrippable 是上一条的反向对照：
// schema 可正常剥离时三个工具都必须保留（收紧成 fail-closed 不能把功能删掉）。
func TestF88FindingWorkflowKeepsAllToolsWhenSchemaStrippable(t *testing.T) {
	oldPolicy := FindingTrafficBindingEnabled
	t.Cleanup(func() { FindingTrafficBindingEnabled = oldPolicy })
	FindingTrafficBindingEnabled = func() bool { return false }

	ts := NewToolSet(nil, "fixture")
	out, guidance := findingWorkflowTools("worker", []actool.CoreTool{ts.addFinding(), ts.addHint(), ts.addHint()})
	if len(out) != 3 {
		t.Fatalf("可正常剥离的工具不应被剔除，got %d", len(out))
	}
	if guidance != "" {
		t.Fatalf("开关关闭时不注入自动绑定指引，got %q", guidance)
	}
}

// TestF88ColdDigestsDegradedEntryStaysVisible 锁定 M-3。
//
// 修复前：DigestMembers 失败 → 只记日志 → member_count: 0 + freshness: 0 → 排序后排
// 到末尾，超过 cap 时被截进 cold_digests_more（只剩裸 id），LLM 会把它读成「一个没有
// 任何成员的折叠区」。修复后：member_count = -1（未知）且永不截断。
func TestF88ColdDigestsDegradedEntryStaysVisible(t *testing.T) {
	broken := degradedDigestEntry(7, "body-7", errF88Members)
	items := []digestItem{
		{id: 1, entry: map[string]any{"id": 1, "body": "b1", "member_count": 2}, freshness: 900},
		{id: 2, entry: map[string]any{"id": 2, "body": "b2", "member_count": 2}, freshness: 800},
		{id: 7, entry: broken, degraded: true},
	}
	shown, more := selectColdDigests(items, 1)

	// 降级项本身永不被截断；正常项仍按原有 cap 规则溢出到 moreIDs。
	for _, id := range more {
		if id == 7 {
			t.Fatalf("降级 digest 不能被推进 moreIDs（只剩裸 id）: more=%v", more)
		}
	}
	if len(more) != 1 || more[0] != 2 {
		t.Fatalf("正常项的 cap 截断语义被改动: more=%v", more)
	}
	if len(shown) != 2 {
		t.Fatalf("降级 digest + cap 内的正常项都应展示，got %d", len(shown))
	}
	if shown[0]["id"] != int64(7) {
		t.Fatalf("降级 digest 应排在最前（freshness 未知、不可埋掉），got %#v", shown[0])
	}
	// 修复前这里是 0，与「真的没有成员」不可区分。
	if got := shown[0]["member_count"]; got != -1 {
		t.Fatalf("读失败必须记 member_count=-1（未知），got %v", got)
	}
	if s, _ := shown[0]["members_error"].(string); !strings.Contains(s, "读取成员列表失败") {
		t.Fatalf("必须带可区分的错误字段: %#v", shown[0])
	}
	if shown[1]["member_count"] != 2 {
		t.Fatalf("正常项语义被改动: %#v", shown[1])
	}

	// 正常项之间仍按最新成员 id 降序，且仍受 cap 约束。
	items2 := []digestItem{
		{id: 1, entry: map[string]any{"id": int64(1)}, freshness: 900},
		{id: 2, entry: map[string]any{"id": int64(2)}, freshness: 800},
	}
	shown2, more2 := selectColdDigests(items2, 1)
	if len(shown2) != 1 || len(more2) != 1 || shown2[0]["id"] != int64(1) || more2[0] != 2 {
		t.Fatalf("正常排序/截断被改动: shown=%v more=%v", shown2, more2)
	}
}

// TestF88DecomposeGoalsDistinguishesReadFailureFromNoOutput 锁定 M-2。
//
// 修复前：ListByKind 失败只 log 后 return nil，与「LLM 没产出目标」在调用方眼里
// 完全一样（都是空切片），于是 server/goals.go 的兜底分支会把「原始目标」当作单目标
// **凭空写入一个新节点** —— 而这时拆解结果其实可能已经落库了。
// 修复后：读失败以 error 传播，调用方据此不做兜底写入。
//
// 关键对照：两组用例的**唯一差别**是 store 能不能读（其他输入逐字相同）。
// 修复前两者都返回 (nil, nil)。
func TestF88DecomposeGoalsDistinguishesReadFailureFromNoOutput(t *testing.T) {
	d := testDB(t)
	defer d.Close()
	task, err := d.CreateTaskWithOptions("f88 goals readback", "readback distinction", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	ts := d.Exploration(task.ExplorationID)

	// provider 只回一段纯文本、不调用 set_goals ⇒ 复现「LLM 没产出目标」。
	prov := captureUsageProvider{stream: func(_ context.Context, yield func(llm.StreamEvent, error) bool) {
		if !yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "no goals here"}, nil) {
			return
		}
		yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "end_turn"}, nil)
	}}

	// --- 用例 A：store 可读 + LLM 无产出 ⇒ (nil, nil)，调用方走兜底是**正确**的 ---
	specs, err := DecomposeGoalsWithProvider(context.Background(), prov, t.TempDir(), "goal A", "desc", nil, ts, 0, false, 0, nil)
	if err != nil {
		t.Fatalf("LLM 无产出不应报错（这是正常的兜底场景）: %v", err)
	}
	if len(specs) != 0 {
		t.Fatalf("无产出时应返回空切片, got %v", specs)
	}

	// --- 用例 B：唯一变化 = store 读不了 ⇒ 必须把失败传播出去 ---
	// 关闭连接池是最干净的注入方式：不改 DDL、不留全局状态，且正是「DB 挂了」的形态。
	if err := d.Close(); err != nil {
		t.Fatal(err)
	}
	specs, err = DecomposeGoalsWithProvider(context.Background(), prov, t.TempDir(), "goal A", "desc", nil, ts, 0, false, 0, nil)
	if err == nil {
		t.Fatalf("读回目标失败必须返回 error（修复前只记日志、返回 nil，与「无产出」不可区分 → 凭空写节点）")
	}
	if len(specs) != 0 {
		t.Fatalf("读失败时不应返回任何 spec, got %v", specs)
	}
	if !strings.Contains(err.Error(), "回读目标节点失败") {
		t.Fatalf("错误信息应指明是回读失败: %v", err)
	}

	// --- 反向对照：nil store 仍是 (nil, nil)（没有 store 就没有回读，语义不变）---
	specs, err = DecomposeGoalsWithProvider(context.Background(), prov, t.TempDir(), "goal A", "desc", nil, nil, 0, false, 0, nil)
	if err != nil || len(specs) != 0 {
		t.Fatalf("nil store 语义被改动: specs=%v err=%v", specs, err)
	}

	// --- 反向对照：prov == nil 也仍是 (nil, nil)，且不会去读 store ---
	specs, err = DecomposeGoalsWithProvider(context.Background(), nil, t.TempDir(), "goal A", "desc", nil, ts, 0, false, 0, nil)
	if err != nil || len(specs) != 0 {
		t.Fatalf("无 provider 语义被改动: specs=%v err=%v", specs, err)
	}
}

// brokenMemberSource is a digestMemberSource whose member read always fails — the
// injection point for M-3's "DigestMembers 读失败" trigger.
type brokenMemberSource struct{}

func (brokenMemberSource) DigestMembers(int64) ([]int64, error) { return nil, errF88Members }

// TestF88ColdDigestEntryKeepsBodyWhenMemberReadFails 用**真实 digest 节点** + 会失败的
// 成员读取，覆盖 M-3 的触发路径（DigestMembers 报错 = 查询失败）。
//
// 修复前的可观测结果：只记日志、ms 保持 nil ⇒ member_count == 0 + freshness == 0，
// 与「这个摘要真的没有成员」不可区分；随后被排到末尾、可能截进 cold_digests_more
// （只剩裸 id），而 cold_digests 是折叠冷节点的唯一出口。
// 修复后：member_count == -1（未知）+ members_error，body 仍可见。
func TestF88ColdDigestEntryKeepsBodyWhenMemberReadFails(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { d.Close() })
	task, err := d.CreateTaskWithOptions("f88 digest degraded", "member read failure", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	ts := d.Exploration(task.ExplorationID)

	digestID, err := ts.AddDigest(map[string]any{"body": "f88 folded body"}, nil)
	if err != nil {
		t.Fatal(err)
	}
	node, err := ts.GetNode(digestID)
	if err != nil || node == nil {
		t.Fatalf("读回 digest 节点失败: node=%v err=%v", node, err)
	}

	got := coldDigestEntry(brokenMemberSource{}, node).entry
	if got["body"] != "f88 folded body" {
		t.Fatalf("body 必须保留（它就是折叠冷区的实际内容）: %#v", got)
	}
	// 修复前这里是 0 —— LLM 会把它读成「一个没有任何成员的折叠区」而丢弃。
	if got["member_count"] != -1 {
		t.Fatalf("读失败必须记 member_count=-1（未知），got %v", got["member_count"])
	}
	if s, _ := got["members_error"].(string); !strings.Contains(s, "读取成员列表失败") {
		t.Fatalf("必须带可区分的错误字段: %#v", got)
	}
	if !coldDigestEntry(brokenMemberSource{}, node).degraded {
		t.Fatalf("读失败必须标记为 degraded，否则排序时会和正常项一样被埋到末尾")
	}

	// 反向对照：成员读得到时仍是真实计数，且不带 error 字段、不标 degraded。
	factID, err := ts.AddNode(db.KindFact, map[string]any{"summary": "healthy member"}, 0, "confirmed", "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	healthyID, err := ts.AddDigest(map[string]any{"body": "healthy body"}, []int64{factID})
	if err != nil {
		t.Fatal(err)
	}
	healthyNode, err := ts.GetNode(healthyID)
	if err != nil || healthyNode == nil {
		t.Fatalf("读回 healthy digest 失败: %v", err)
	}
	item := coldDigestEntry(ts, healthyNode)
	if item.degraded {
		t.Fatalf("正常 digest 不应被标记 degraded")
	}
	if item.entry["member_count"] != 1 || item.entry["members_error"] != nil {
		t.Fatalf("正常 digest 语义被改动: %#v", item.entry)
	}
	if item.freshness != factID {
		t.Fatalf("freshness 应为最新成员 id %d, got %d", factID, item.freshness)
	}
}

// TestF88InsertAssetsUsesAssetGateRules 锁定 M-4：insert_assets 的规则集必须与
// db.AssetGateRules 同源，不能再有第三份手工拼装。用真实闸门行为反向验证同源。
func TestF88InsertAssetsUsesAssetGateRules(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { d.Close() })
	task, err := d.CreateTaskWithOptions("f88 gate rules", "asset gate rule source", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	taskID := task.ID
	as := d.Assets()

	// 任务级 allow 白名单 + 任务级 block：两者必须同时生效。
	if _, err := as.CreateTaskInterceptRule(taskID, "allow", "fuzzy_domain", "f88-allowed.example.com", "f88 gate rules", true); err != nil {
		t.Fatal(err)
	}
	if _, err := as.CreateTaskInterceptRule(taskID, "block", "fuzzy_domain", "f88-blocked.allowed.example.com", "f88 gate rules", true); err != nil {
		t.Fatal(err)
	}
	block, allow, err := as.AssetGateRules(taskID)
	if err != nil {
		t.Fatal(err)
	}
	if len(allow) != 1 || !allow[0].Enabled || allow[0].Action != "allow" {
		t.Fatalf("AssetGateRules allow 语义: %#v", allow)
	}
	if len(block) == 0 {
		t.Fatalf("AssetGateRules block 语义: %#v", block)
	}

	ts := NewToolSet(nil, "")
	ts.SetAssetStore(as, d.Companies())
	ts.SetTaskID(taskID)
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM assets WHERE domain IN ('in.f88-allowed.example.com','f88-blocked.allowed.example.com','out.f88-scope.example.com')`)
	})

	out := callInsertAssets(t, ts, map[string]any{"assets": []any{
		map[string]any{"type": "root_domain", "domain": "in.f88-allowed.example.com"},
		map[string]any{"type": "root_domain", "domain": "f88-blocked.allowed.example.com"},
		map[string]any{"type": "root_domain", "domain": "out.f88-scope.example.com"},
	}})

	results, _ := out["results"].([]any)
	errsRaw, _ := out["errors"].([]any)
	if len(results) != 1 {
		t.Fatalf("只应有白名单内的那一条通过，got results=%v errors=%v", results, errsRaw)
	}
	if len(errsRaw) != 2 {
		t.Fatalf("两条被拒项都应报错（拦截 + 不在允许范围），got %v", errsRaw)
	}
	var inScope, blockedByTask, outOfScope int
	if err := d.QueryRow(`SELECT
	  count(*) FILTER (WHERE domain='in.f88-allowed.example.com'),
	  count(*) FILTER (WHERE domain='f88-blocked.allowed.example.com'),
	  count(*) FILTER (WHERE domain='out.f88-scope.example.com')
	FROM assets`).Scan(&inScope, &blockedByTask, &outOfScope); err != nil {
		t.Fatal(err)
	}
	if inScope != 1 || blockedByTask != 0 || outOfScope != 0 {
		t.Fatalf("闸门语义与 AssetGateRules 不一致: in=%d blocked=%d out=%d", inScope, blockedByTask, outOfScope)
	}
}

// TestF88BlockRevivedFollowsHotSetAncestorClosure 锁定 M-10。
//
// 构造 M → P → G（M 是 P 的父、P 是 G 的父，即 M 是 G 的任意层祖先），三者都已
// settled；压缩期间把 G 重开为 open：
//   - hotSet 会把「活意图的任意层祖先」都判 hot ⇒ M 应为 hot；
//   - 修复前的 blockRevived 只查「自身/直接父/直接子」，看到 P 不活、M 无活子 ⇒ 漏判；
//   - 修复后必须与 hotSet 一致（M 判 hot，从而不被写进 covers 折叠）。
func TestF88BlockRevivedFollowsHotSetAncestorClosure(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { d.Close() })
	task, err := d.CreateTaskWithOptions("f88 revived closure", "deep ancestor revival", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	ts := d.Exploration(task.ExplorationID)

	mid, err := ts.AddNode(db.KindIntent, map[string]any{"summary": "M"}, 0, "done", "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	pid, err := ts.AddNode(db.KindIntent, map[string]any{"summary": "P"}, 0, "done", "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	gid, err := ts.AddNode(db.KindIntent, map[string]any{"summary": "G"}, 0, "done", "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	// Edge direction: From = parent/upstream (see coldgraph.go header).
	if err := ts.Link(mid, db.RelDerivedFrom, pid); err != nil { // M is P's parent
		t.Fatal(err)
	}
	if err := ts.Link(pid, db.RelDerivedFrom, gid); err != nil { // P is G's parent
		t.Fatal(err)
	}

	g, _, err := loadColdGraph(ts)
	if err != nil {
		t.Fatal(err)
	}
	roundStartHot := g.hotSet() // 三者都 done ⇒ 全冷
	if roundStartHot[mid] || roundStartHot[pid] || roundStartHot[gid] {
		t.Fatalf("precondition: chain must be cold, got %v", roundStartHot)
	}

	// 压缩期间 G 被 ReopenIntent 置为 open（深度 2 的复活）。
	if err := ts.SetIntentState(gid, "open"); err != nil {
		t.Fatal(err)
	}

	revived, err := blockRevived(context.Background(), ts, roundStartHot, []int64{mid, pid})
	if err != nil {
		t.Fatal(err)
	}
	// 修复前：M 被判为未复活 → 会被写进 covers 折叠（折叠热节点不可逆）。
	if !revived[mid] {
		t.Fatalf("M 是活意图 G 的祖先 ⇒ 按 hotSet 必须判 hot（修复前只查一跳，会漏判并折叠它）")
	}
	if !revived[pid] {
		t.Fatalf("P 是 G 的直接父，也必须判 hot")
	}

	// 反向对照：整条链都 settle 时不得判 hot（否则冷折叠永不生效）。
	if err := ts.SetIntentState(gid, "done"); err != nil {
		t.Fatal(err)
	}
	revivedCold, err := blockRevived(context.Background(), ts, roundStartHot, []int64{mid, pid})
	if err != nil {
		t.Fatal(err)
	}
	if revivedCold[mid] || revivedCold[pid] {
		t.Fatalf("无活意图时不应判 hot（否则折叠永不生效）: %v", revivedCold)
	}
}

// TestF88FoldBlockAddDigestFailureAsksToStop 锁定 M-9：AddDigest 真失败时必须返回
// true（调用方中止本轮），而不是所有路径都 return false 的死代码。
// 触发方式：members 里放不存在的 id ⇒ covers 边的 dst_id 外键约束必然失败。
func TestF88FoldBlockAddDigestFailureAsksToStop(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { d.Close() })
	task, err := d.CreateTaskWithOptions("f88 foldblock stop", "add digest failure", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	ts := d.Exploration(task.ExplorationID)

	prov := captureUsageProvider{stream: func(_ context.Context, yield func(llm.StreamEvent, error) bool) {
		if !yield(llm.StreamEvent{Type: llm.SETextDelta, Text: "f88 digest body"}, nil) {
			return
		}
		yield(llm.StreamEvent{Type: llm.SEMessageDelta, StopReason: "end_turn"}, nil)
	}}
	c := NewCompactor(prov, "test-model")

	// 健康折叠：一个 settled intent + 两个 yields 事实，covers 正常写入。
	intent, err := ts.AddNode(db.KindIntent, map[string]any{"summary": "i"}, 0, "done", "test", nil)
	if err != nil {
		t.Fatal(err)
	}
	var facts []int64
	for _, s := range []string{"a", "b"} {
		f, err := ts.AddNode(db.KindFact, map[string]any{"summary": s}, 0, "confirmed", "test", nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := ts.Link(intent, db.RelYields, f); err != nil {
			t.Fatal(err)
		}
		facts = append(facts, f)
	}
	g, nodeByID, err := loadColdGraph(ts)
	if err != nil {
		t.Fatal(err)
	}
	cvers, err := ts.ContentVersions()
	if err != nil {
		t.Fatal(err)
	}
	hot := g.hotSet()

	healthy := block{Members: facts, Anchors: []int64{intent}}
	if stop := c.foldBlock(context.Background(), ts, g, healthy, nodeByID, cvers, 1, hot); stop {
		t.Fatalf("健康折叠不得返回 true")
	}
	covered, err := ts.CoveredMembers()
	if err != nil {
		t.Fatal(err)
	}
	if _, ok := covered[facts[0]]; !ok {
		t.Fatalf("健康折叠未写入 covers: %v", covered)
	}

	// 失败的块级提交：members 指向不存在的节点（covers 的 dst_id 外键失败），
	// 且 len(members) ≥ K 所以不会提前 return。修复前这里必然返回 false。
	broken := block{Members: []int64{1 << 61, 1<<61 + 1}, Anchors: []int64{intent}}
	if stop := c.foldBlock(context.Background(), ts, g, broken, nodeByID, cvers, 1, hot); !stop {
		t.Fatalf("AddDigest 失败时必须返回 true（修复前所有路径都 return false，是死代码）")
	}
}
