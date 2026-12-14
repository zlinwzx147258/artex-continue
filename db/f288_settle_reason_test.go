package db

import "testing"

// F288/R353 · 缺陷 2：exhausted/blocked 的 reason 100% 不落库。
//
// R353 在生产库实测：6338/6338 exhausted 的 delete_reason 为 NULL、227/227 blocked
// 的 blocked_reason 为 NULL —— 即两条终态路径一个原因都不写。诊断「这个方向为什么
// 死了」只能翻 stderr。本文件的用例断言的是【行里能读回原因】，不是日志里有原因：
// 日志删掉后行为必须不变，否则不算修复。

// f288NewIntent 建一条 running 的意图（worker 领取后的形态），供各终态写入用例复用。
func f288NewIntent(t *testing.T, es *ExplorationStore, state string) int64 {
	t.Helper()
	id, err := es.AddNode(KindIntent, map[string]any{"summary": "f288 settle probe"}, 5, state, "planner", nil)
	if err != nil {
		t.Fatal(err)
	}
	return id
}

func f288Store(t *testing.T) (*DB, *ExplorationStore) {
	t.Helper()
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { _ = d.Close() })
	expID, err := d.CreateExploration("f288 settle reason", "prove reasons are durable")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM explorations WHERE id=$1`, expID) })
	return d, d.Exploration(expID)
}

// TestF288SettleExhaustedWritesDeleteReason is the RED/GREEN core of defect 2.
//
// RED (before this fix): CompareAndSetIntentState hard-set blocked_reason=NULL and
// never touched delete_reason, so an exhausted row came back with BOTH columns NULL —
// exactly the 6338/6338 measured in production. GREEN: the settlement writes the
// cause into the column that owns it, and the value survives a re-read.
func TestF288SettleExhaustedWritesDeleteReason(t *testing.T) {
	_, es := f288Store(t)
	id := f288NewIntent(t, es, "running")

	reason := "timeout: run_seconds=1200 budget exhausted"
	ok, err := es.SettleIntentState(id, "running", "exhausted", reason)
	if err != nil {
		t.Fatalf("SettleIntentState: %v", err)
	}
	if !ok {
		t.Fatal("settle reported no row changed — intent did not leave 'running'")
	}
	n, err := es.GetNode(id)
	if err != nil || n == nil {
		t.Fatalf("read back: n=%+v err=%v", n, err)
	}
	if n.State != "exhausted" {
		t.Fatalf("state=%q, want exhausted", n.State)
	}
	if n.DeleteReason != reason {
		t.Fatalf("delete_reason=%q, want %q（reason 没落库 = R353 的原症状）", n.DeleteReason, reason)
	}
	// exhausted 不是「依赖意义上的 blocked」：budget 只是到点，blocked_reason 不该被
	// 借用，否则 ReopenIntentsByBlockedReason 会把它当成配额阻塞去重开。
	if n.BlockedReason != "" {
		t.Fatalf("exhausted 行的 blocked_reason 应为空，实得 %q", n.BlockedReason)
	}
}

// TestF288SettleBlockedWritesBlockedReason 覆盖第二条终态：blocked 必须写
// blocked_reason —— ReopenIntentsByBlockedReason 就是按这个值匹配的，写成空串会让
// 该意图在配额恢复后【永远】不会被自动重开（R353 的 227/227 全 NULL 正是这形态）。
func TestF288SettleBlockedWritesBlockedReason(t *testing.T) {
	_, es := f288Store(t)
	id := f288NewIntent(t, es, "running")

	reason := "model_error: upstream 502"
	if ok, err := es.SettleIntentState(id, "running", "blocked", reason); err != nil || !ok {
		t.Fatalf("settle blocked: ok=%v err=%v", ok, err)
	}
	n, err := es.GetNode(id)
	if err != nil || n == nil {
		t.Fatalf("read back: n=%+v err=%v", n, err)
	}
	if n.State != "blocked" || n.BlockedReason != reason {
		t.Fatalf("state=%q blocked_reason=%q, want blocked/%q", n.State, n.BlockedReason, reason)
	}
}

// TestF288SettleDoneWritesNoReason 守住「done 不该带原因」：done 是正常跑完，给它写
// 一个 delete_reason 会污染「被删/被掐」的语义，也会让 UI 把成功显示成异常。
func TestF288SettleDoneWritesNoReason(t *testing.T) {
	_, es := f288Store(t)
	id := f288NewIntent(t, es, "running")

	if ok, err := es.SettleIntentState(id, "running", "done", "should-not-land"); err != nil || !ok {
		t.Fatalf("settle done: ok=%v err=%v", ok, err)
	}
	n, err := es.GetNode(id)
	if err != nil || n == nil {
		t.Fatalf("read back: n=%+v err=%v", n, err)
	}
	if n.State != "done" {
		t.Fatalf("state=%q, want done", n.State)
	}
	if n.DeleteReason != "" || n.BlockedReason != "" {
		t.Fatalf("done 行不该带原因：delete=%q blocked=%q", n.DeleteReason, n.BlockedReason)
	}
}

// TestF288SettleRejectsNonTerminalAndStaleState 守住 CAS 语义：
// ① 不接受的 state（stopped/paused/open）必须报错且不动行；
// ② expected 与实际不符时不得覆盖（并发收尾的旧调用不能把别人的结论改掉）。
func TestF288SettleRejectsNonTerminalAndStaleState(t *testing.T) {
	_, es := f288Store(t)
	id := f288NewIntent(t, es, "running")

	for _, bad := range []string{"stopped", "paused", "open", "running", "deleted", ""} {
		if _, err := es.SettleIntentState(id, "running", bad, "x"); err == nil {
			t.Fatalf("state=%q 应被拒绝，却返回 nil", bad)
		}
	}
	n, err := es.GetNode(id)
	if err != nil || n == nil || n.State != "running" {
		t.Fatalf("被拒绝的写入不得改动行：n=%+v err=%v", n, err)
	}

	// expected 不符：行已是 running，调用方却以为 paused。
	ok, err := es.SettleIntentState(id, "paused", "exhausted", "stale")
	if err != nil {
		t.Fatalf("stale expected 不该报 DB 错误: %v", err)
	}
	if ok {
		t.Fatal("expected 不符时不得改动行（CAS 语义）")
	}
	if n, _ := es.GetNode(id); n == nil || n.State != "running" {
		t.Fatalf("stale CAS 之后 state 被改了：%+v", n)
	}
}

// TestF288SettleReasonSurvivesLaterTransition 是缺陷 2 的第二层：一次「普通」状态重写
// 不能把已经写对的 blocked_reason 抹回 NULL。
//
// SetIntentState 原来对所有 state 一律 blocked_reason=NULL，于是「先 blocked（写对）
// → 之后任何一次 SetIntentState('blocked')」就把原因清掉，症状与完全没写一样（100%
// NULL）。生产上 227/227 blocked 全 NULL 就是这个形状：原因写进去了，又被后一次写覆盖。
// 锁住这条，修复才算闭环 —— 只改收尾路径会留下这条路。
//
// 注意：经过 ReopenIntent 是另一个合法的清空点（重开意味着上次的阻塞已解除，旧原因
// 若留着会让 ReopenIntentsByBlockedReason 把新一次运行误判成旧阻塞），所以这里刻意
// 用【不经过 open 的直接重写】来隔离这条缺陷。
func TestF288SettleReasonSurvivesLaterTransition(t *testing.T) {
	_, es := f288Store(t)
	id := f288NewIntent(t, es, "running")

	if ok, err := es.SettleIntentState(id, "running", "blocked", "llm_quota_exhausted"); err != nil || !ok {
		t.Fatalf("settle blocked: ok=%v err=%v", ok, err)
	}
	// 配额恢复后另一条路径把同一个 blocked 状态再写一遍（例如批量重试的收尾）——
	// 这不是"解除阻塞"，原因必须留着。
	if err := es.SetIntentState(id, "blocked"); err != nil {
		t.Fatalf("SetIntentState blocked: %v", err)
	}
	n, err := es.GetNode(id)
	if err != nil || n == nil {
		t.Fatalf("read back: n=%+v err=%v", n, err)
	}
	if n.State != "blocked" {
		t.Fatalf("state=%q, want blocked", n.State)
	}
	if n.BlockedReason != "llm_quota_exhausted" {
		t.Fatalf("blocked_reason=%q —— 一次普通状态重写把原因抹掉了（R353 的 NULL 症状复现）", n.BlockedReason)
	}
	// 反向守一条：真正重开（回 open）必须清空，否则旧的配额原因会毒化下一次判断。
	if _, err := es.ReopenIntent(id); err != nil {
		t.Fatalf("ReopenIntent: %v", err)
	}
	if n, _ := es.GetNode(id); n == nil || n.BlockedReason != "" {
		t.Fatalf("重开后 blocked_reason 应清空，实得 %+v", n)
	}
}
