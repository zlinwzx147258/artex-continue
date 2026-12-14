package db

import (
	"testing"
)

// TestSkillUsageLedger writes a few rows and checks the three aggregates the
// skills page relies on: per-skill totals (resolved calls only), the miss list,
// and the recent-call list. Rows are namespaced by a unique skill name so the
// shared dev DB stays usable and the test cleans up after itself.
func TestSkillUsageLedger(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	// fix(F161): Close 必须**最后**执行，所以用 t.Cleanup 且第一个注册
	// （t.Cleanup 是 LIFO）。原来的 `defer d.Close()` 在本函数体 return 时立刻跑，
	// 早于所有 t.Cleanup，于是清理语句全部拿到 "sql: database is closed"。
	t.Cleanup(func() { d.Close() })

	const (
		skillA  = "zz-test-skill-a"
		missing = "zz-test-skill-missing"
	)
	// fix(F161): 清理按**前缀**覆盖整个测试命名空间，而不是只删这两个精确名。
	// 两个原因：
	//  1. 自我修复：上一轮进程被 kill / 用例 panic 时留下的同前缀残留，在这里收掉；
	//  2. 这样清理语句与下面写入时用的名字不必逐字对应，改名字不会静默漏清。
	// 前缀 `zz-test-skill-` 由本文件独占（全仓库 grep 只有这里写它），
	// 因此前缀清理不会碰任何别的测试或真实数据。
	const skillNamespace = "zz-test-skill-%"
	cleanup := func() {
		if _, err := d.Exec(`DELETE FROM skill_usage WHERE skill LIKE $1`, skillNamespace); err != nil {
			t.Errorf("F161: 清理 %s 的 skill_usage 残留失败: %v", skillNamespace, err)
		}
	}
	cleanup()
	t.Cleanup(cleanup)

	rows := []*SkillUsage{
		{Skill: skillA, AgentKey: "worker", TaskID: 991, ExplorationID: 5, IntentID: 7, ArgsLen: 12, Found: true},
		{Skill: skillA, AgentKey: "worker", TaskID: 991, ExplorationID: 5, ArgsLen: 0, Found: true},
		{Skill: skillA, AgentKey: "planner", TaskID: 992, ExplorationID: 6, Found: true},
		{Skill: skillA, AgentKey: "chatbot", SessionID: "conv-1", Found: true},
		{Skill: missing, AgentKey: "worker", TaskID: 991, Found: false},
		{Skill: missing, AgentKey: "worker", TaskID: 991, Found: false},
	}
	for _, r := range rows {
		if err := d.InsertSkillUsage(r); err != nil {
			t.Fatalf("insert %s: %v", r.Skill, err)
		}
	}

	stats, err := d.SkillStats()
	if err != nil {
		t.Fatal(err)
	}
	var got *SkillStat
	for i := range stats {
		if stats[i].Skill == skillA {
			got = &stats[i]
		}
		if stats[i].Skill == missing {
			t.Fatalf("misses must not appear in SkillStats: %+v", stats[i])
		}
	}
	if got == nil {
		t.Fatalf("skill %s absent from SkillStats", skillA)
	}
	if got.Calls != 4 {
		t.Errorf("calls: want 4, got %d", got.Calls)
	}
	// 991 + 992; the chat row has a NULL task_id and COUNT(DISTINCT) skips NULLs.
	if got.Tasks != 2 {
		t.Errorf("tasks: want 2, got %d", got.Tasks)
	}
	if len(got.Agents) != 3 {
		t.Errorf("agents: want 3 distinct, got %v", got.Agents)
	}
	if got.LastUsed == nil {
		t.Error("last_used must be set")
	}

	// fix(F161): 用足够大的 limit，让别的测试的 miss 行挤不掉本用例的行。
	//
	// 原来写死 MissingSkillStats(10)：该函数是「读全量 live → 合并归档 → 在 Go 侧
	// 按 calls 降序截断 top-N」。共享测试库里只要攒下 ≥10 个"计数更高"的外来 miss
	// skill 名，`missing`（只有 2 次调用，必然排在末尾）就会被截掉，
	// 断言于是报 "missing calls: want 2, got 0" —— 症状看起来像"账本少计了"，
	// 实际是被无关数据挤出榜单。F161 实测正是如此：task_archives 里 5 条
	// f124-miss-target-* 聚合快照各带 100000 次计数，合并后稳稳占据前 5 名。
	//
	// 这里取 200（MissingSkillStats 的上限），并把"到底为什么没找到"打印出来：
	// 若将来上限也不够，输出能直接区分「真的没写进去」与「又被挤掉了」。
	const missLimit = 200
	miss, err := d.MissingSkillStats(missLimit)
	if err != nil {
		t.Fatal(err)
	}
	missCalls := -1
	for _, m := range miss {
		if m.Skill == missing {
			missCalls = m.Calls
		}
	}
	if missCalls != 2 {
		// 名字不在返回榜里（missCalls==-1）时，把榜单尾部一并报出来：被截断与真缺失
		// 是两种完全不同的故障，报错里必须能分辨。
		names := make([]string, 0, len(miss))
		for _, m := range miss {
			names = append(names, m.Skill)
		}
		t.Errorf("missing calls: want 2, got %d（limit=%d，返回 %d 行；%s 是否在榜内=%v）",
			missCalls, missLimit, len(miss), missing, missCalls >= 0)
		if missCalls < 0 {
			t.Errorf("F161 诊断: MissingSkillStats(%d) 返回的名字: %v", missLimit, names)
		}
	}

	calls, err := d.RecentSkillCalls(skillA, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(calls) != 4 {
		t.Fatalf("recent calls: want 4, got %d", len(calls))
	}
	// newest first
	for i := 1; i < len(calls); i++ {
		if calls[i].TS.After(calls[i-1].TS) {
			t.Errorf("recent calls not newest-first at %d", i)
		}
	}

	byTask, err := d.SkillCallsByTask(991)
	if err != nil {
		t.Fatal(err)
	}
	var taskCalls int
	for _, s := range byTask {
		if s.Skill == skillA {
			taskCalls = s.Calls
		}
		if s.Skill == missing {
			t.Errorf("misses must not appear in SkillCallsByTask: %+v", s)
		}
	}
	if taskCalls != 2 {
		t.Errorf("task 991 calls: want 2, got %d", taskCalls)
	}
}
