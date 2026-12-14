package agent

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
	actool "github.com/Autumn-27/norma/tool"
)

// F288/R353 · 缺陷 1 的端到端闸门：planner 的 add_intent 不得把同一方向再开一代。
//
// R353 实测：goal 12180 的同一 NDK/AOSP 面连跑 6 代（26689→…→27164），
// task14 近 24h 的 326 条意图 summary 100% 唯一（所以不是文本复制，是"同一个面换个
// 说法就再派一次"）。本文件从工具入口（而不是 store 方法）断言行为：
//   - 同一资产 + 不同措辞 → 返回同一个 id（reopened），行数不增加；
//   - 不同资产/goal 的方向 → 照常新建（不能因为一刀切去重把新目标也吃掉）；
//   - 重试预算用尽 → 报错且不新建（死循环必须有终止条件）。

// f288PlannerTask 建一个带 origin fact 的任务，返回 worker=planner 的 ToolSet。
func f288PlannerTask(t *testing.T, tag string) (*db.DB, *db.ExplorationStore, *ToolSet, int64) {
	t.Helper()
	d := testDB(t)
	t.Cleanup(func() { d.Close() }) // LIFO: runs after the task delete below
	created, err := d.CreateTaskWithOptions("f288 "+tag, "f288 test", db.TaskCreateOptions{})
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(created.ID) })
	ts := d.Exploration(created.ExplorationID)
	tools := NewToolSet(ts, "planner")
	tools.SetTaskID(created.ID)
	tools.SetAssetStore(d.Assets(), d.Companies())
	origin, err := ts.OriginFactID()
	if err != nil || origin == 0 {
		t.Fatalf("origin fact: id=%d err=%v", origin, err)
	}
	return d, ts, tools, origin
}

// f288AssetFor 建一个真实资产（意图锚点有 FK 到 assets）。
func f288AssetFor(t *testing.T, d *db.DB, tag string) int64 {
	t.Helper()
	id, err := d.Assets().UpsertRootDomain(db.UpsertRootDomainReq{
		Domain: fmt.Sprintf("f288-%s-%d.example.test", tag, time.Now().UnixNano()),
	})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.Assets().DeleteByIDs([]int64{id}) })
	return id
}

// f288IntentCount 数本探索里的意图行数 —— 死循环的可见度量就是它在涨。
func f288IntentCount(t *testing.T, ts *db.ExplorationStore) int {
	t.Helper()
	all, err := ts.ListByKind(db.KindIntent, 1000)
	if err != nil {
		t.Fatal(err)
	}
	n := 0
	for _, node := range all {
		if node.State != db.StateIntentDeleted {
			n++
		}
	}
	return n
}

// f288AddIntent 走真实工具入口（含 schema 校验/批量分支），返回解析后的结果与是否报错。
// 单条模式返回纯文本（"intent created: N" / "intent reopened: N"），批量模式返回 JSON —
// 两种形态都要按真实契约解析，否则测试会把成功误判成失败（假红）。
func f288AddIntent(t *testing.T, tools *ToolSet, payload string) (map[string]any, bool) {
	t.Helper()
	result, err := tools.addIntent().Call(context.Background(), json.RawMessage(payload), nil)
	if err != nil {
		t.Fatalf("add_intent call: %v", err)
	}
	raw := result.Flatten()
	if result.IsError {
		return map[string]any{"_raw": raw}, true
	}
	var out map[string]any
	if e := json.Unmarshal([]byte(raw), &out); e == nil {
		return out, false
	}
	return map[string]any{"_raw": raw}, false
}

// f288CreatedID 从单条或批量返回里取出意图 id。
func f288CreatedID(t *testing.T, out map[string]any) int64 {
	t.Helper()
	if ids, ok := out["ids"].([]any); ok && len(ids) == 1 {
		return int64(ids[0].(float64))
	}
	raw, _ := out["_raw"].(string)
	for _, prefix := range []string{"intent created: ", "intent reopened: "} {
		if strings.HasPrefix(raw, prefix) {
			rest := strings.TrimPrefix(raw, prefix)
			if i := strings.IndexAny(rest, "（( "); i > 0 {
				rest = rest[:i]
			}
			var id int64
			if _, err := fmt.Sscanf(strings.TrimSpace(rest), "%d", &id); err == nil && id > 0 {
				return id
			}
		}
	}
	t.Fatalf("返回里取不到意图 id: %v", out)
	return 0
}

// TestF288AddIntentReopensInsteadOfRespawning is the RED/GREEN core of defect 1.
//
// RED (before): every add_intent INSERTed a row. Six identical-direction re-dispatches
// produced six rows that each went exhausted — the measured 6-generation loop, with
// the prior attempt's transcript/facts orphaned each time.
// GREEN: the second dispatch on the same asset revives the SAME row, so the measure
// that matters (intent count for this direction) stops at 1.
func TestF288AddIntentReopensInsteadOfRespawning(t *testing.T) {
	d, ts, tools, _ := f288PlannerTask(t, "reopen")
	assetID := f288AssetFor(t, d, "reopen")
	assetJSON, _ := json.Marshal(assetID)

	// 第 1 代：全新方向 → 新建。
	first, isErr := f288AddIntent(t, tools, fmt.Sprintf(
		`{"summary":"枚举 NDK/AOSP ready 队列并寻找可注入面","asset_ids":[%s]}`, assetJSON))
	if isErr {
		t.Fatalf("第一代意图应正常创建: %v", first)
	}
	if n := f288IntentCount(t, ts); n != 1 {
		t.Fatalf("第一代之后意图数=%d, want 1", n)
	}

	// 第 1 代跑成 exhausted（生产上 100% 是这个终态）。
	firstID := f288CreatedID(t, first)
	if ok, err := ts.SettleIntentState(firstID, "open", "exhausted",
		"timeout: run_seconds=1200 budget exhausted"); err != nil || !ok {
		t.Fatalf("settle 第一代: ok=%v err=%v", ok, err)
	}

	// 第 2 代：同一资产、完全不同措辞（生产的真实形状）→ 必须复用，不能新建。
	second, isErr := f288AddIntent(t, tools, fmt.Sprintf(
		`{"summary":"从 build.prop 侧重新验证那批设备上的可写路径","asset_ids":[%s]}`, assetJSON))
	if isErr {
		t.Fatalf("续派同一方向不该报错: %v", second)
	}
	if n := f288IntentCount(t, ts); n != 1 {
		t.Fatalf("同一方向重派后意图数=%d, want 1（新建了一代 = R353 的死循环）", n)
	}
	if got := f288CreatedID(t, second); got != firstID {
		t.Fatalf("续派返回 id=%d, want 同一行 %d（新建了一代 = 死循环）", got, firstID)
	}
	// 单条分支必须显式说"复用"，否则 planner 会以为"新 work 已下发"，正是维持循环的信念。
	if raw, _ := second["_raw"].(string); !strings.Contains(raw, "reopened") {
		t.Fatalf("单条返回没标明这是复用（planner 会误以为新建）: %v", second)
	}
	// 复用后该行必须回到可领取状态，且带着上次的原因。
	node, err := ts.GetNode(firstID)
	if err != nil || node == nil {
		t.Fatalf("read back: n=%+v err=%v", node, err)
	}
	if node.State != "open" {
		t.Fatalf("复用后 state=%q, want open", node.State)
	}
	var p map[string]any
	_ = json.Unmarshal(node.Payload, &p)
	if note, _ := p["resume_note"].(string); !strings.Contains(note, "run_seconds=1200") {
		t.Fatalf("resume_note 没把上次原因带给 worker: %q", note)
	}
}

// TestF288AddIntentDifferentDirectionsStillCreate 守住反面：去重不能变成一刀切。
// 不同资产、以及同任务内完全不同的方向，都必须照常新建 —— 否则"修死循环"会换来
// "新目标永远派不下去"（覆盖度直接塌）。
func TestF288AddIntentDifferentDirectionsStillCreate(t *testing.T) {
	d, ts, tools, _ := f288PlannerTask(t, "distinct")
	a := f288AssetFor(t, d, "distinct-a")
	b := f288AssetFor(t, d, "distinct-b")
	aj, _ := json.Marshal(a)
	bj, _ := json.Marshal(b)

	if _, isErr := f288AddIntent(t, tools, fmt.Sprintf(`{"summary":"资产 A 上的深度利用","asset_ids":[%s]}`, aj)); isErr {
		t.Fatal("A 方向创建失败")
	}
	if _, isErr := f288AddIntent(t, tools, fmt.Sprintf(`{"summary":"资产 B 上的深度利用","asset_ids":[%s]}`, bj)); isErr {
		t.Fatal("B 方向创建失败")
	}
	if n := f288IntentCount(t, ts); n != 2 {
		t.Fatalf("两个不同资产的方向各应新建，意图数=%d, want 2", n)
	}

	// 无资产、措辞完全不同的两个方向也必须分开。
	if _, isErr := f288AddIntent(t, tools, `{"summary":"审计 JWT 签发服务的时间戳校验"}`); isErr {
		t.Fatal("无资产方向 1 创建失败")
	}
	if _, isErr := f288AddIntent(t, tools, `{"summary":"对 CDN 边缘节点做 Host 头注入"}`); isErr {
		t.Fatal("无资产方向 2 创建失败")
	}
	if n := f288IntentCount(t, ts); n != 4 {
		t.Fatalf("两个无关的无资产方向各应新建，意图数=%d, want 4", n)
	}
}

// TestF288AddIntentRefusesSpentDirection 是缺陷 1 的终止性闸门。
//
// 复用解决了"每次换新行"，但同一步被无限续派等于把循环换个形状继续。预算用尽后
// add_intent 必须拒绝并明确要求换打法 —— 这条是"死循环真的会停"的唯一证据。
func TestF288AddIntentRefusesSpentDirection(t *testing.T) {
	d, ts, tools, _ := f288PlannerTask(t, "spent")
	assetID := f288AssetFor(t, d, "spent")
	assetJSON, _ := json.Marshal(assetID)
	payload := fmt.Sprintf(`{"summary":"反复卡在同一步的方向","asset_ids":[%s]}`, assetJSON)

	created, isErr := f288AddIntent(t, tools, payload)
	if isErr {
		t.Fatalf("首次创建失败: %v", created)
	}
	intentID := f288CreatedID(t, created)

	// 反复「跑成 exhausted → 再派同一方向」，直到预算耗尽。
	for i := 0; i < db.MaxIntentResumes; i++ {
		if ok, err := ts.SettleIntentState(intentID, "open", "exhausted", "max_turns: 撞步数上限"); err != nil || !ok {
			t.Fatalf("settle #%d: ok=%v err=%v", i, ok, err)
		}
		out, isErr := f288AddIntent(t, tools, payload)
		if isErr {
			t.Fatalf("第 %d 次续派在预算内，不该报错: %v", i+1, out)
		}
	}

	// 预算已用完：再派必须被拒（报错），且不得新增行。
	if ok, err := ts.SettleIntentState(intentID, "open", "exhausted", "max_turns: 撞步数上限"); err != nil || !ok {
		t.Fatalf("settle final: ok=%v err=%v", ok, err)
	}
	before := f288IntentCount(t, ts)
	out, isErr := f288AddIntent(t, tools, payload)
	if !isErr {
		t.Fatalf("重试预算用尽后仍接受同一方向（死循环无终止条件）: %v", out)
	}
	if raw, _ := out["_raw"].(string); !strings.Contains(raw, "换一条本质不同的打法") {
		t.Fatalf("拒绝时必须要求换打法，实得: %s", raw)
	}
	if after := f288IntentCount(t, ts); after != before {
		t.Fatalf("被拒的派发仍新增了意图行：%d → %d", before, after)
	}
}

// TestF288CompactIntentsSurfacesReasonAndResumeCount 是缺陷 2 的「可用性」一环：
// 原因写进库里不等于 planner 看得见。graph_overview 的意图压缩视图必须把
// reason 与 resume_count 交给模型，否则读不到原因 = 仍然只能靠日志。
func TestF288CompactIntentsSurfacesReasonAndResumeCount(t *testing.T) {
	_, ts, tools, _ := f288PlannerTask(t, "display")
	id, err := ts.AddNode(db.KindIntent, map[string]any{"summary": "已收尾的方向"}, 5, "running", "planner", nil)
	if err != nil {
		t.Fatal(err)
	}
	reason := "timeout: run_seconds=1200 budget exhausted"
	if ok, err := ts.SettleIntentState(id, "running", "exhausted", reason); err != nil || !ok {
		t.Fatalf("settle: ok=%v err=%v", ok, err)
	}
	// 先确认 exhausted 的 reason 出现在概览里（recent_done 一窗）。
	overview := tools.graphOverviewData()
	raw, err := json.Marshal(overview)
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw), reason) {
		t.Fatalf("graph_overview 没把 exhausted 的原因交给 planner（仍只能翻日志）: %s", raw)
	}
	// 再续派一次：该行回到 frontier，resume_count 必须让"已续派"可见。
	if ok, err := ts.ReopenIntentWithNote(id, "接着上次做"); err != nil || !ok {
		t.Fatalf("reopen: ok=%v err=%v", ok, err)
	}
	raw2, err := json.Marshal(tools.graphOverviewData())
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(raw2), "resume_count") {
		t.Fatalf("graph_overview 没暴露 resume_count（已续派的行看起来仍像全新的）: %s", raw2)
	}
}

// TestF288SettledReasonDisplayContract 锁显示层的两列分工：exhausted 读 delete_reason，
// blocked 读 blocked_reason，done 与旧行返回空（不编造原因）。
func TestF288SettledReasonDisplayContract(t *testing.T) {
	cases := []struct {
		name string
		node *db.Node
		want string
	}{
		{"nil", nil, ""},
		{"exhausted", &db.Node{State: "exhausted", DeleteReason: "timeout: run_seconds=1200 budget exhausted"},
			"timeout: run_seconds=1200 budget exhausted"},
		{"blocked", &db.Node{State: "blocked", BlockedReason: "model_error: 502"}, "model_error: 502"},
		{"done", &db.Node{State: "done"}, ""},
		// 修复前的旧行两列都空：显示层不得凭空造原因。
		{"legacy-null", &db.Node{State: "exhausted"}, ""},
	}
	for _, c := range cases {
		if got := settledReason(c.node); got != c.want {
			t.Fatalf("%s: settledReason()=%q, want %q", c.name, got, c.want)
		}
	}
}

// 编译期确认工具返回类型未被测试辅助函数误用。
var _ actool.CoreTool = nil

// TestF288HumanDispatchOverridesSpentBudget 守住角色分工：预算拒绝对【planner】生效
// （planner 再派一次就是死循环第 N 代），但人对同一方向显式下发时是知情覆盖 ——
// 人不会被"预算用完"这种系统内部账目挡住，而且这里没有后续 planner 轮次，
// 循环不会自己重新形成。两边都必须落到同一行（复用），不新建。
func TestF288HumanDispatchOverridesSpentBudget(t *testing.T) {
	d, ts, plannerTools, _ := f288PlannerTask(t, "human")
	assetID := f288AssetFor(t, d, "human")
	assetJSON, _ := json.Marshal(assetID)
	payload := fmt.Sprintf(`{"summary":"人会手动重跑的方向","asset_ids":[%s]}`, assetJSON)

	created, isErr := f288AddIntent(t, plannerTools, payload)
	if isErr {
		t.Fatalf("首次创建失败: %v", created)
	}
	intentID := f288CreatedID(t, created)
	// 把预算耗光。
	for i := 0; i <= db.MaxIntentResumes; i++ {
		if ok, err := ts.SettleIntentState(intentID, "open", "exhausted", "timeout: run_seconds=1200"); err != nil || !ok {
			t.Fatalf("settle #%d: ok=%v err=%v", i, ok, err)
		}
		if i < db.MaxIntentResumes {
			if _, e := f288AddIntent(t, plannerTools, payload); e {
				t.Fatalf("预算内第 %d 次续派报错", i+1)
			}
		}
	}

	// planner 再派：必须被拒。
	if _, isErr := f288AddIntent(t, plannerTools, payload); !isErr {
		t.Fatal("planner 在预算用尽后仍能派同一方向")
	}
	before := f288IntentCount(t, ts)

	// 人工下发：必须成功，且复用同一行。
	humanTools := NewToolSet(ts, "human")
	humanTools.SetTaskID(plannerTools.taskID)
	humanTools.SetAssetStore(d.Assets(), d.Companies())
	out, isErr := f288AddIntent(t, humanTools, payload)
	if isErr {
		t.Fatalf("人工下发被预算挡住: %v", out)
	}
	if got := f288CreatedID(t, out); got != intentID {
		t.Fatalf("人工下发得到 id=%d, want 复用 %d", got, intentID)
	}
	if after := f288IntentCount(t, ts); after != before {
		t.Fatalf("人工复用了却新增了行：%d → %d", before, after)
	}
	node, err := ts.GetNode(intentID)
	if err != nil || node == nil || node.State != "open" {
		t.Fatalf("人工重开后 state 应为 open: n=%+v err=%v", node, err)
	}
}

// TestF288ReusePolicyByState 是 lead 指定的三态矩阵，从工具入口走一遍：
//
//	① exhausted 方向重派 → 复用（同一 id）
//	② blocked   方向重派 → 复用（同一 id）
//	③ stopped   方向重派 → 【新建】（不重开）
//
// ①② 是「试过没做成 / 被卡住」，上次的教训仍然适用，必须复用同一行以免重派生代；
// ③ 是「这件事不必再做了」——engine 在任务已判 done 时就把在跑的 run 标 stopped，
// 用户手动停掉的 worker 也落这里。重开它会在任务结束之后又拉起一个 worker。
func TestF288ReusePolicyByState(t *testing.T) {
	cases := []struct {
		state     string
		wantReuse bool
	}{
		{"exhausted", true},
		{"blocked", true},
		{"stopped", false},
	}
	for _, c := range cases {
		t.Run(c.state, func(t *testing.T) {
			d, ts, tools, _ := f288PlannerTask(t, "policy-"+c.state)
			assetID := f288AssetFor(t, d, "policy-"+c.state)
			assetJSON, _ := json.Marshal(assetID)
			payload := fmt.Sprintf(`{"summary":"状态矩阵方向 %s","asset_ids":[%s]}`, c.state, assetJSON)

			created, isErr := f288AddIntent(t, tools, payload)
			if isErr {
				t.Fatalf("首次创建失败: %v", created)
			}
			firstID := f288CreatedID(t, created)
			// 直接把行放到目标终态（worker 收尾后的形态），并清掉 resume_count，
			// 确保接下来考验的是【状态判据】而不是重试预算。
			if _, err := d.Exec(`UPDATE exploration_nodes SET state=$1, payload = payload - 'resume_count' WHERE id=$2`,
				c.state, firstID); err != nil {
				t.Fatalf("置 state=%s: %v", c.state, err)
			}

			again, isErr := f288AddIntent(t, tools, payload)
			if isErr {
				t.Fatalf("state=%s 重派不该报错: %v", c.state, again)
			}
			gotID := f288CreatedID(t, again)
			total := f288IntentCount(t, ts)

			if c.wantReuse {
				if gotID != firstID || total != 1 {
					t.Fatalf("state=%s 应复用同一行 #%d，实得 id=%d 总数=%d", c.state, firstID, gotID, total)
				}
				if raw, _ := again["_raw"].(string); !strings.Contains(raw, "reopened") {
					t.Fatalf("state=%s 复用时必须标明 reopened: %v", c.state, again)
				}
				node, err := ts.GetNode(firstID)
				if err != nil || node == nil || node.State != "open" {
					t.Fatalf("state=%s 复用后应回到 open: n=%+v err=%v", c.state, node, err)
				}
				return
			}
			// 不得复用：必须新建一条，旧行保持 stopped 不动。
			if gotID == firstID {
				t.Fatalf("state=%s 被复用了（want 新建）—— 任务结束后会被重新拉起", c.state)
			}
			if total != 2 {
				t.Fatalf("state=%s 应新建一行(总数 2)，实得总数=%d", c.state, total)
			}
			prior, err := ts.GetNode(firstID)
			if err != nil || prior == nil || prior.State != "stopped" {
				t.Fatalf("state=%s 的旧行不该被改动: n=%+v err=%v", c.state, prior, err)
			}
		})
	}
}
