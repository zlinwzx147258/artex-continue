package db

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/notify"
)

// F116 回归：OCR Medium 里「错误分类 / 静默假成功 / 缓存不失效」这一簇。
//
// 这些都是「形状正确但语义错」的缺陷：调用方拿到 nil 或 200 却什么都没发生。
// 用例断言的都是**行为**（错误是不是可判定 sentinel、content_version 有没有变），
// 不是日志有没有打——日志行删掉后行为必须不变，否则就不是修复。

// OCR 52/53/213/214/215：全局资产拦截规则的 更新/删除/启停 对不存在的 id
// 必须报 ErrAssetInterceptRuleNotFound，而不是 nil。
//
// 修复前：delete/toggle 拿到 RowsAffected()==0 却被忽略，返回 nil → handler 回
// 200 {"deleted":id}/{"ok":true}；update 拿到 pgx.ErrNoRows 的裸错误 → handler 回
// 500 "no rows in result set"。两者都无法与「数据库故障」区分。
func TestF116AssetInterceptRuleMissingIDIsDetectable(t *testing.T) {
	d := notifyTestDB(t)

	rule, err := d.CreateAssetInterceptRule("fuzzy_domain", "f116-missing.example", "f116", true)
	if err != nil {
		t.Fatal(err)
	}
	if err := d.DeleteAssetInterceptRule(rule.ID); err != nil {
		t.Fatalf("删除真实存在的规则应成功: %v", err)
	}
	// 已删除的 id：三个变更入口都必须给出可判定 sentinel，而不是「影响 0 行也算成功」。
	if _, err := d.UpdateAssetInterceptRule(rule.ID, "fuzzy_domain", "x.example", "f116", true); !errors.Is(err, ErrAssetInterceptRuleNotFound) {
		t.Fatalf("Update 已删除规则: err=%v，期望 ErrAssetInterceptRuleNotFound", err)
	}
	if err := d.DeleteAssetInterceptRule(rule.ID); !errors.Is(err, ErrAssetInterceptRuleNotFound) {
		t.Fatalf("Delete 已删除规则: err=%v，期望 ErrAssetInterceptRuleNotFound", err)
	}
	if err := d.ToggleAssetInterceptRule(rule.ID, false); !errors.Is(err, ErrAssetInterceptRuleNotFound) {
		t.Fatalf("Toggle 已删除规则: err=%v，期望 ErrAssetInterceptRuleNotFound", err)
	}

	// 正常路径不能被这次改动搞坏：存在的规则仍要能改、能启停。
	live, err := d.CreateAssetInterceptRule("fuzzy_domain", "f116-live.example", "f116", true)
	if err != nil {
		t.Fatal(err)
	}
	defer d.DeleteAssetInterceptRule(live.ID)
	if _, err := d.UpdateAssetInterceptRule(live.ID, "fuzzy_domain", "f116-updated.example", "f116", true); err != nil {
		t.Fatalf("更新存在的规则不应失败: %v", err)
	}
	if err := d.ToggleAssetInterceptRule(live.ID, false); err != nil {
		t.Fatalf("启停存在的规则不应失败: %v", err)
	}
}

// OCR 71/72/235：约束的 更新/删除 对不存在的 id 必须报 ErrConstraintNotFound。
//
// 修复前是 fmt.Errorf("约束不存在") 裸字符串，handler 只能统一映射成 500，
// 一个本该 404 的请求被报成服务端故障。
func TestF116ConstraintMissingIsSentinel(t *testing.T) {
	d := notifyTestDB(t)
	expID, err := d.CreateExploration("f116 constraints", "goal")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Exec(`DELETE FROM explorations WHERE id=$1`, expID)
	store := d.Exploration(expID)

	if err := store.UpdateConstraint(987654321, "deny", "不存在的约束"); !errors.Is(err, ErrConstraintNotFound) {
		t.Fatalf("Update 不存在的约束: err=%v，期望 ErrConstraintNotFound", err)
	}
	if err := store.DeleteConstraint(987654321); !errors.Is(err, ErrConstraintNotFound) {
		t.Fatalf("Delete 不存在的约束: err=%v，期望 ErrConstraintNotFound", err)
	}

	// 正常路径必须保持：新增→改→删全程无错。
	id, err := store.AddConstraint("deny", "禁止访问 .gov", "human")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.UpdateConstraint(id, "deny", "禁止访问 .gov.cn"); err != nil {
		t.Fatalf("更新存在的约束不应失败: %v", err)
	}
	if err := store.DeleteConstraint(id); err != nil {
		t.Fatalf("删除存在的约束不应失败: %v", err)
	}
}

// OCR 275：重发投递时，只有「不存在/状态不允许」才是客户端错误，
// 且 sentinel 必须可判定（此前所有错误都回 400，DB 故障被当成坏输入）。
func TestF116RetryDeliveryNotRetryableIsSentinel(t *testing.T) {
	d := notifyTestDB(t)
	ctx := context.Background()

	if err := d.RetryNotificationDelivery(ctx, 987654321); !errors.Is(err, ErrNotificationDeliveryNotRetryable) {
		t.Fatalf("重发不存在的投递: err=%v，期望 ErrNotificationDeliveryNotRetryable", err)
	}

	// 已送达的投递：同样属于「状态不允许」，必须走同一个 sentinel。
	// 走真实的 fan-out 路径（与 notification_test.go 一致），不手搓投递行。
	ch := newTestChannel(t, d, notify.KindDingTalk, NotifyModeRealtime, `{}`)
	addTestEvent(t, d, notify.EventFindingCreated, 5001, notify.Snapshot{Severity: "high"})
	if _, _, err := d.FanOutPendingEvents(ctx, 100); err != nil {
		t.Fatal(err)
	}
	claimed, err := d.ClaimRealtimeDeliveries(ctx, ch.ID, 10, time.Minute)
	if err != nil || len(claimed) != 1 {
		t.Fatalf("渠道应可领取 1 条待发投递: %v (%d)", err, len(claimed))
	}
	deliveryID := claimed[0].ID
	if err := d.MarkDeliveriesSent(ctx, []int64{deliveryID}); err != nil {
		t.Fatal(err)
	}
	if err := d.RetryNotificationDelivery(ctx, deliveryID); !errors.Is(err, ErrNotificationDeliveryNotRetryable) {
		t.Fatalf("重发已送达的投递: err=%v，期望 ErrNotificationDeliveryNotRetryable", err)
	}
	// 反向保证：可重发的失败投递不能被新的分类挡住（否则改动就变成了「全拒」）。
	// F402 (B-39): FailDeliveries 只接受 sending 态，构造第二条投递经 sending → failed。
	addTestEvent(t, d, notify.EventFindingCreated, 5002, notify.Snapshot{Severity: "high"})
	if _, _, err := d.FanOutPendingEvents(ctx, 100); err != nil {
		t.Fatal(err)
	}
	claimed2, err := d.ClaimRealtimeDeliveries(ctx, ch.ID, 10, time.Minute)
	if err != nil || len(claimed2) != 1 {
		t.Fatalf("第二条投递领取失败: %v (%d)", err, len(claimed2))
	}
	if err := d.FailDeliveries(ctx, []int64{claimed2[0].ID}, "f116 制造失败态"); err != nil {
		t.Fatal(err)
	}
	if err := d.RetryNotificationDelivery(ctx, claimed2[0].ID); err != nil {
		t.Fatalf("failed 投递必须仍可重发: %v", err)
	}
}

// OCR 45：DSL 的递归下降解析与 SQL 递归构建都必须有嵌套上限。
//
// 这不是「输入太大」而是「不可恢复」：`dsl` 直接来自 HTTP query 参数，
// "((((((…1…))))))" 每层 '(' 吃一个 Go 栈帧，栈耗尽后 Go 无法 recover，
// 整个服务进程退出（不是这一个请求失败）。本用例同时覆盖解析侧与构建侧。
func TestF116DSLNestingIsBounded(t *testing.T) {
	// The depth below is a FIXED literal, deliberately not derived from maxDSLDepth:
	// a test that scales its own input with the constant cannot detect the constant
	// being raised (it just regenerates a deep-enough query). 5000 is far past any
	// real query and far past any sane limit.
	const tooDeep = 5000
	deep := strings.Repeat("(", tooDeep) + "domain=example.com" + strings.Repeat(")", tooDeep)
	if _, err := ParseDSL(deep); err == nil {
		t.Fatal("超深嵌套必须被拒绝，否则解析递归会耗尽栈")
	}
	if err := ValidateDSL(deep); err == nil {
		t.Fatal("ValidateDSL 也必须拒绝超深嵌套（HTTP 入参路径）")
	}
	// 构建侧同样要挡：不能只靠解析侧的上限。这里手工构造一棵超深 AST
	// （真实路径是 ParseDSL 的输出，但 build 是导出可达的，两个上限不能脱节）。
	deepTree := leafNode(Expr{Field: "domain", Op: "=", Value: "example.com"})
	for i := 0; i < 5000; i++ {
		deepTree = orNode([]*astNode{deepTree})
	}
	if _, _, err := buildDSLWhere(deepTree); err == nil {
		t.Fatal("构建侧也必须拒绝超深 AST")
	}
	// 浅层 AST 必须仍能正常构建（守卫不能误伤）。
	if _, _, err := buildDSLWhere(orNode([]*astNode{
		leafNode(Expr{Field: "domain", Op: "=", Value: "a.com"}),
		leafNode(Expr{Field: "domain", Op: "=", Value: "b.com"}),
	})); err != nil {
		t.Fatalf("浅层 AST 不该被拒: %v", err)
	}

	// 正常深度必须继续可用 —— 上限只能挡住畸形输入，不能误伤真实查询。
	for _, ok := range []string{
		"domain=example.com",
		"(domain=a.com OR domain=b.com) AND prot==443",
		"((domain=a.com))",
		"a.com OR b.com AND c.com",
	} {
		if _, err := ParseDSL(ok); err != nil {
			t.Fatalf("正常查询 %q 不该被拒绝: %v", ok, err)
		}
	}

	// 边界：maxDSLDepth-1 层括号必须仍被接受（上限本身不是 off-by-one）。
	atLimit := strings.Repeat("(", maxDSLDepth-1) + "domain=example.com" + strings.Repeat(")", maxDSLDepth-1)
	if _, err := ParseDSL(atLimit); err != nil {
		t.Fatalf("恰好 %d 层嵌套应被接受: %v", maxDSLDepth-1, err)
	}
	// 而 maxDSLDepth+1 层必须被拒 —— 上下两侧都有断言，改动常量会立刻被发现。
	overLimit := strings.Repeat("(", maxDSLDepth+1) + "domain=example.com" + strings.Repeat(")", maxDSLDepth+1)
	if _, err := ParseDSL(overLimit); err == nil {
		t.Fatalf("%d 层嵌套必须被拒绝", maxDSLDepth+1)
	}
}

// OCR 84：ReopenIntent / ReopenBlockedIntents 把意图改回 open 时必须 bump
// content_version —— 与 SetNodeState / SetIntentState / CompareAndSetIntentState 一致。
//
// 为什么这不是纯风格：agent/coldgraph.go 的 blockSignature 逐个成员哈希
// content_version，版本不变时已折叠的冷块签名**仍然匹配**，缓存里的旧正文继续
// 遮蔽这个刚回到 frontier 的节点，重跑的意图在概览里看不见。
func TestF116ReopenIntentBumpsContentVersion(t *testing.T) {
	d := notifyTestDB(t)
	expID, err := d.CreateExploration("f116 reopen", "goal")
	if err != nil {
		t.Fatal(err)
	}
	defer d.Exec(`DELETE FROM explorations WHERE id=$1`, expID)
	store := d.Exploration(expID)

	versionOf := func(id int64) int {
		t.Helper()
		var v int
		if err := d.QueryRow(`SELECT content_version FROM exploration_nodes WHERE id=$1`, id).Scan(&v); err != nil {
			t.Fatal(err)
		}
		return v
	}

	// --- 单条重开 ---
	id, err := store.AddIntent(map[string]any{"summary": "f116 reopen single"}, 5, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	if err := store.SetIntentState(id, "blocked"); err != nil {
		t.Fatal(err)
	}
	before := versionOf(id)
	reopened, err := store.ReopenIntent(id)
	if err != nil {
		t.Fatal(err)
	}
	if !reopened {
		t.Fatal("blocked 意图应可重开")
	}
	if after := versionOf(id); after == before {
		t.Fatalf("ReopenIntent 未 bump content_version（仍为 %d）：冷块签名不会失效，重跑的意图被旧摘要遮蔽", before)
	}

	// 已经 open 的意图不该被重开，也不该被无谓地改版本。
	if reopened, err := store.ReopenIntent(id); err != nil || reopened {
		t.Fatalf("open 意图不该被重开: reopened=%v err=%v", reopened, err)
	}

	// --- 批量重开 ---
	b1, err := store.AddIntent(map[string]any{"summary": "f116 batch 1"}, 5, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	b2, err := store.AddIntent(map[string]any{"summary": "f116 batch 2"}, 5, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	for _, bid := range []int64{b1, b2} {
		if err := store.SetIntentState(bid, "blocked"); err != nil {
			t.Fatal(err)
		}
	}
	v1, v2 := versionOf(b1), versionOf(b2)
	n, err := store.ReopenBlockedIntents()
	if err != nil {
		t.Fatal(err)
	}
	if n != 2 {
		t.Fatalf("应重开 2 条 blocked 意图，得到 %d", n)
	}
	if versionOf(b1) == v1 || versionOf(b2) == v2 {
		t.Fatalf("ReopenBlockedIntents 未 bump content_version（%d/%d 未变）", v1, v2)
	}

	// 状态确实回到了 open（行为保持）。
	var state string
	if err := d.QueryRow(`SELECT state FROM exploration_nodes WHERE id=$1`, b1).Scan(&state); err != nil {
		t.Fatal(err)
	}
	if state != "open" {
		t.Fatalf("批量重开后状态应为 open，得到 %q", state)
	}
}

// OCR 243（同一类）：SetTerminalStatusGuarded 在驱动无法报告影响行数时，
// 不能返回 won=false+nil —— 调用方会据此跳过内存态更新并报成功，
// 让「数据库已终态」与「活动句柄仍非终态」长期不一致。
//
// 这里用「已终态的任务」走正常路径，验证 won 的语义边界没被改坏；
// 驱动级 RowsAffected 失败无法在真库上构造，故只做正向+幂等断言。
func TestF116TerminalStatusGuardedIdempotent(t *testing.T) {
	d := notifyTestDB(t)
	task, err := d.CreateTask("f116 terminal guard", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer d.Exec(`DELETE FROM tasks WHERE id=$1`, task.ID)

	won, err := d.SetTerminalStatusGuarded(task.ID, "done")
	if err != nil || !won {
		t.Fatalf("首次置终态应为 won=true: won=%v err=%v", won, err)
	}
	// 第二次必须是 won=false + nil —— 这是「先到先得」的语义，不是错误。
	won, err = d.SetTerminalStatusGuarded(task.ID, "timeout")
	if err != nil {
		t.Fatalf("重复置终态不该报错: %v", err)
	}
	if won {
		t.Fatal("已有终态时不该再 win")
	}
	var status string
	if err := d.QueryRow(`SELECT status FROM tasks WHERE id=$1`, task.ID).Scan(&status); err != nil {
		t.Fatal(err)
	}
	if status != "done" {
		t.Fatalf("首个终态应保留 done，得到 %q", status)
	}
}
