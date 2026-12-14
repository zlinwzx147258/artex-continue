package server

import (
	"errors"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// =====================================================================
// F98 · R57 §4.6：engine.go 的 SetIntentBlockedReason 静默失败
//
// R57 原文：「`server/engine.go:1162` `_ = t.Store.SetIntentBlockedReason(...)` 丢错误
// 且无日志 —— 它同时 `SET state='blocked'`；失败 → 意图永远停在 running、无
// blocked_reason、无日志，而紧邻 else（1164-1166）反而有日志。这就是「任务卡住不推进」
// 的静默成型路径。」
//
// 判据不是「有没有日志」，而是**失败是否留下可见且可播报的信号、以及意图最终落在
// 哪个状态**。因此这里把两个观测点都做成可注入的，而不是去数 log 输出：
//   - e.blockFailForTest：SetIntentBlockedReason 的注入点（默认直连 store）；
//   - e.emitActivity / e.appendActivity：失败说明的落库+扇出通道（生产实现见 engine.go）。
// =====================================================================

// f98BlockError 是注入的写失败，带可辨识的原文，用来断言它确实被传播出去。
var f98BlockError = errors.New("f98: injected SetIntentBlockedReason failure (simulated 08006)")

// errF98CASMiss 模拟回退 CAS 不命中（意图已不在 running）。
var errF98CASMiss = errors.New("f98: injected transitionIntentState failure")

// TestF98BlockIntentForLLMQuotaWritesReason 是正例：写成功时意图必须落成
// blocked + reason（ReopenIntentsByBlockedReason 只认这个形态）。
func TestF98BlockIntentForLLMQuotaWritesReason(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()
	task, err := m.CreateTask("f98 quota block", "block intent", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) }()

	intentID, err := task.Store.AddIntent(map[string]any{"action": "x"}, 1, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	e := NewEngine(m)
	if !e.blockIntentForLLMQuota(task, "work#1", &db.Node{ID: intentID}) {
		t.Fatal("写成功时 blockIntentForLLMQuota 应返回 true（意图已终态）")
	}
	state, reason := f98IntentState(t, m, intentID)
	if state != "blocked" || reason != db.IntentBlockedLLMQuota {
		t.Fatalf("want blocked/%s, got %s/%q", db.IntentBlockedLLMQuota, state, reason)
	}
}

// TestF98BlockIntentQuotaFailureFallsBackToBlocked 是缺陷 3 的主判据。
//
// 注入一次写失败（保留真实 DB，只替换这一个调用），断言：
//  1. 不再返回 true —— 调用方知道这不是干净的成功；
//  2. 意图**不得留在 running**：回退路径把它落成 blocked（缺 blocked_reason 是降级，
//     但不再制造「永远 running、无人知晓」）；
//  3. 失败被如实记录：一条错误级活动记录带上了 DB 错误原文，并且经 emitActivity
//     扇出（生产里就是 /logs 与任务详情页看到的那个通道）。
func TestF98BlockIntentQuotaFailureFallsBackToBlocked(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()
	task, err := m.CreateTask("f98 quota fail", "block intent fail", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) }()

	intentID, err := task.Store.AddIntent(map[string]any{"action": "x"}, 1, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	if err := task.Store.SetIntentState(intentID, "running"); err != nil {
		t.Fatal(err)
	}

	e := NewEngine(m)
	calls := 0
	e.blockFailForTest = func(id int64, reason string) error {
		calls++
		return f98BlockError
	}
	// 记录被扇出的活动，不拦截落库：行必须真的写进 activity。
	var fanned []db.Activity
	e.activitySpyForTest = func(a db.Activity) { fanned = append(fanned, a) }

	if e.blockIntentForLLMQuota(task, "work#1", &db.Node{ID: intentID}) {
		t.Fatal("注入写失败后不应返回 true（否则调用方以为意图已终态）")
	}
	if calls != 3 {
		t.Fatalf("写失败应重试 3 次再放弃，实际 %d 次", calls)
	}

	// 1) 意图必须已经离开 running。
	state, reason := f98IntentState(t, m, intentID)
	if state == "running" {
		t.Fatal("写失败后意图仍停在 running —— 这正是 R57 的静默卡死路径")
	}
	if state != "blocked" {
		t.Fatalf("回退应落成 blocked，实际 %s（reason=%q）", state, reason)
	}
	if reason != "" {
		t.Fatalf("回退路径写不出 blocked_reason，实际 %q", reason)
	}

	// 2) 失败必须可见，且带上真实错误原文。
	if len(fanned) == 0 {
		t.Fatal("写失败后没有扇出任何活动记录（运维在 /logs 与任务详情页都看不到）")
	}
	var hit *db.Activity
	for i := range fanned {
		if fanned[i].IsError && strings.Contains(fanned[i].Detail, f98BlockError.Error()) {
			hit = &fanned[i]
			break
		}
	}
	if hit == nil {
		t.Fatalf("扇出的活动记录未携带 DB 错误原文 %q: %+v", f98BlockError, fanned)
	}
	if !strings.Contains(hit.Detail, "不会") && !strings.Contains(hit.Detail, "自动重开") {
		t.Fatalf("活动记录未说明「不会自动重开」这一后果，运维无从判断要手工重试: %q", hit.Detail)
	}
	// 活动记录也必须真的落库（否则重启后无痕）。
	var n int
	if err := m.pg.QueryRow(`SELECT COUNT(*) FROM activity WHERE node_id=$1 AND is_error`, intentID).Scan(&n); err != nil {
		t.Fatalf("数活动记录失败: %v", err)
	}
	if n == 0 {
		t.Fatal("失败说明没有落库（activity 无该意图的 is_error 行）")
	}
}

// TestF98BlockIntentQuotaBothWritesFailIsLoud 覆盖最坏形态：主写与回退 CAS 都失败，
// 意图真的卡在 running。此时必须留下明确的「需要人工处理」信号，而不是安静地卡住。
func TestF98BlockIntentQuotaBothWritesFailIsLoud(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()
	task, err := m.CreateTask("f98 quota both fail", "block intent both fail", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) }()

	intentID, err := task.Store.AddIntent(map[string]any{"action": "x"}, 1, nil, "planner")
	if err != nil {
		t.Fatal(err)
	}
	if err := task.Store.SetIntentState(intentID, "running"); err != nil {
		t.Fatal(err)
	}

	e := NewEngine(m)
	e.blockFailForTest = func(id int64, reason string) error { return f98BlockError }
	// 回退 CAS 也失败：把 expected 状态改成不可能命中的值即可（CAS 返回 !changed）。
	e.transitionIntentForTest = func(store *db.ExplorationStore, id int64, expected, state string) error {
		return errF98CASMiss
	}
	var fanned []db.Activity
	e.activitySpyForTest = func(a db.Activity) { fanned = append(fanned, a) }

	if e.blockIntentForLLMQuota(task, "work#1", &db.Node{ID: intentID}) {
		t.Fatal("两边都失败时不应返回 true")
	}
	state, _ := f98IntentState(t, m, intentID)
	if state != "running" {
		t.Fatalf("本用例的前提是意图卡在 running，实际 %s", state)
	}
	if len(fanned) == 0 {
		t.Fatal("最坏形态（卡在 running）必须留下可见信号，实际什么都没扇出")
	}
	if !strings.Contains(fanned[0].Detail, "必须人工") && !strings.Contains(fanned[0].Detail, "人工处理") {
		t.Fatalf("最坏形态的说明未要求人工介入: %q", fanned[0].Detail)
	}
}

// f98IntentState 读回意图的 state/blocked_reason（reason 为 NULL 时返回 ""）。
func f98IntentState(t *testing.T, m *Manager, intentID int64) (state, reason string) {
	t.Helper()
	if err := m.pg.QueryRow(`SELECT state, COALESCE(blocked_reason,'') FROM exploration_nodes WHERE id=$1`, intentID).
		Scan(&state, &reason); err != nil {
		t.Fatalf("读回意图状态失败: %v", err)
	}
	return state, reason
}
