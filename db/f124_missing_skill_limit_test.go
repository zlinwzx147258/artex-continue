package db

import (
	"encoding/json"
	"fmt"
	"testing"
	"time"
)

// =====================================================================
// F124 · B 项：MissingSkillStats 的 SQL LIMIT 截断 live 行 → 与归档合并后静默少计
//
// 回归点（db/skill_usage.go）：
//
//	SELECT ... FROM skill_usage WHERE NOT found GROUP BY skill
//	ORDER BY COUNT(*) DESC, skill
//	LIMIT $1              ← 本轮新增（HEAD~1 无 SQL LIMIT，全量读出后在 Go 侧截断）
//
// 该 LIMIT 是**在归档合并之前**截断「live 行」的，而 mergeArchivedSkillStats
// 之后按 skill 名把归档里的 miss 计数**累加**到同名行上：
//
//   - 名字没被截断：calls 累加，正确；
//   - 名字被 SQL LIMIT 截掉、但归档里仍有同名统计：合并会以「0 个 live 调用」为基数
//     重建这一行 → 它的 live 计数被**永久丢弃**（calls 偏小），于是排名偏后，
//     甚至被挤出 top-N —— 一个真实的「模型反复点名但不存在」的 skill 被静默少计。
//
// 用例用一个必定被截掉的 live 行（live=3，而 ≥6 个同类行的 live 计数都大于 3）
// 与一个巨大的归档计数（100000）来把两种行为区分开：
//   - 修前：SQL LIMIT 5 只返回 live 前 5 名 → 目标行不在其中 → 合并后 calls=100000，
//     且整体排序后根本进不了 top-5（因为 live 前 5 名都排在它前面……实际上它会以
//     100000 排第一 —— 关键是 calls 少了那 3）；
//   - 修后：live 全量参与合并 → calls = 100000 + 3。
//
// 断言因此落在「calls 是否精确等于 live+archived」，这是少计的直接判据。
// =====================================================================

// f124SeedMissSkill 插入 n 条指定 skill 的 miss 行（found=false）。
func f124SeedMissSkill(t *testing.T, d *DB, skill string, n int) {
	t.Helper()
	for i := 0; i < n; i++ {
		if err := d.InsertSkillUsage(&SkillUsage{Skill: skill, AgentKey: "worker", TaskID: 991, Found: false}); err != nil {
			t.Fatalf("插入 miss 行失败 (%s): %v", skill, err)
		}
	}
}

// TestF124MissingSkillStatsCountsLiveRowsBeyondSQLLimit 是 B 项的主用例。
func TestF124MissingSkillStatsCountsLiveRowsBeyondSQLLimit(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	// fix(F161): d.Close() 必须在**全部** t.Cleanup 之后执行，所以用 t.Cleanup 注册，
	// 且必须**第一个**注册（t.Cleanup 是 LIFO，最先注册的最后执行）。
	//
	// 原来的 `defer d.Close()` 看起来等价，实际不是：defer 属于测试函数体，在本函数
	// return 时立刻跑；t.Cleanup 注册的回调要等整个函数体（含它的 defer）返回之后才跑。
	// 于是下面 t.Cleanup(cleanup) 里的每一条 d.Exec 都拿到 "sql: database is closed"，
	// 又被 `_, _ =` 静默丢弃 —— 清理从来没有生效过一次。
	// F161 实测：单跑本用例，skill_usage 净增 48 行（3+10+9+8+7+6+5）、
	// task_archives 净增 1 行，且日志里没有任何告警。
	t.Cleanup(func() { d.Close() })

	stamp := time.Now().UnixNano() % 1_000_000
	target := fmt.Sprintf("f124-miss-target-%d", stamp)
	competitors := make([]string, 0, 6)
	for i := 0; i < 6; i++ {
		competitors = append(competitors, fmt.Sprintf("f124-miss-comp-%d-%d", stamp, i))
	}

	// fix(F161): 原来这里是两条 DELETE，第一条的 pattern 由
	// fmt.Sprintf("f124-miss-%%-%d", stamp) 拼出来，实际字符串是 `f124-miss-%-850700`。
	// LIKE 里 `%` 是通配符、`%%` 不是转义（要转义得写 `\%` 或带 ESCAPE），所以那一条
	// 歪打正着仍能匹配本用例的 target 行；真正的问题是第二条 `f124-miss-comp-%` 用**不带
	// stamp** 的宽模式去删竞品行，同时又漏掉了「本用例 target 行」以外的历史 stamp。
	// 但这两条都不是残留的真正成因（见下面 d.Close 的说明）——它们一次都没执行成功过。
	//
	// 现在收敛成**一条**：本用例的命名空间就是 `f124-miss-` 前缀（grep 全仓库确认
	// 只有本文件写这个前缀），前清理与后清理都用它，于是
	//   - 前清理顺带收掉本轮之前任何 stamp 的残留（自我修复）；
	//   - 后清理不再依赖 stamp 是否拼对，也不会因为 `%%` 转义问题而漏行。
	// 错误不再用 `_, _ =` 静默丢弃：清理失败必须让用例变红，否则这类"清理看着有、
	// 实际没跑"的问题只能靠人肉查库发现（F161 之前正是如此，连续 3 轮无人察觉）。
	const f124SkillPrefix = "f124-miss-%"
	cleanup := func() {
		if _, err := d.Exec(`DELETE FROM skill_usage WHERE skill LIKE $1`, f124SkillPrefix); err != nil {
			t.Errorf("F161: 清理 %s 的 skill_usage 残留失败: %v", f124SkillPrefix, err)
		}
	}
	cleanup()
	t.Cleanup(cleanup)

	// live 侧：目标 3 条；6 个竞品分别是 10/9/8/7/6/5 条 —— 都严格大于 3。
	// 于是「live 计数前 5 名」里必然没有目标行（无论库里还有什么别的 miss 行：
	// 别的行只会让排在前面的行更多，不会让目标行往前）。
	f124SeedMissSkill(t, d, target, 3)
	for i, name := range competitors {
		f124SeedMissSkill(t, d, name, 10-i)
	}

	// 归档侧：一条**可见**归档，其 aggregate_stats.missing_skill_stats 里
	// 对同一个 skill 名记了 100000 次 miss。
	const archivedCalls = 100000
	tk, err := d.CreateTask(fmt.Sprintf("F124 miss 归档 %d", stamp), "目标", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		// fix(F161): 删归档行本身不足以清除污染。本用例把 target skill 名写进了
		// task_archives.aggregate_stats->'missing_skill_stats'，而 MissingSkillStats
		// 会把它当作**可见归档**合并进结果（mergeArchivedSkillStats 按 skill 名累加，
		// 归档行只要还在就贡献 100000 次调用）。所以残留有两层：
		//   1. skill_usage 里本用例的 live 行（上面的 cleanup 负责）；
		//   2. task_archives 里带 f124-miss-* skill 名的聚合快照（这里负责）。
		// 实测：F161 修复前跑一轮本用例，skill_usage 的 f124-* 行被"清理"（实为没清），
		// 而 task_archives 稳定净增 1 行、里面 100000 次计数的 skill 名永远留着 ——
		// 这就是"删了又回来"的来源：TestSkillUsageLedger 只删自己的 skill_usage 行，
		// 归档里的巨大计数照样把它挤下 top-10 榜。
		if _, err := d.Exec(`DELETE FROM task_archives WHERE task_id=$1`, tk.ID); err != nil {
			t.Errorf("F161: 清理 task_archives(task_id=%d) 失败: %v", tk.ID, err)
		}
		if _, err := d.Exec(`DELETE FROM tasks WHERE id=$1`, tk.ID); err != nil {
			t.Errorf("F161: 清理 tasks(id=%d) 失败: %v", tk.ID, err)
		}
		InvalidateArchivedTaskAggregatesCache()
	})
	if _, err := d.Exec(`UPDATE tasks SET archived_at=now(), deleted_at=now() WHERE id=$1`, tk.ID); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{
		"missing_skill_stats": []map[string]any{{"skill": target, "calls": archivedCalls}},
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err := d.Exec(`INSERT INTO task_archives(task_id,state,phase,progress,archived_at,aggregate_stats)
VALUES($1,'ready','ready',100,now(),$2::jsonb)`, tk.ID, string(payload)); err != nil {
		t.Fatal(err)
	}
	// 归档集刚变化：指纹会兜住，但测试里显式失效避免依赖缓存实现的偶然性。
	InvalidateArchivedTaskAggregatesCache()

	const limit = 5
	out, err := d.MissingSkillStats(limit)
	if err != nil {
		t.Fatal(err)
	}
	if len(out) != limit {
		t.Fatalf("want %d rows (limit 必须仍然生效), got %d", limit, len(out))
	}

	var got *SkillStat
	for i := range out {
		if out[i].Skill == target {
			got = &out[i]
		}
	}
	if got == nil {
		t.Fatalf("目标 skill 未出现在 top-%d：%s（归档计数 %d 本应把它顶上第一）",
			limit, dumpMissStats(out), archivedCalls)
	}
	want := archivedCalls + 3
	if got.Calls != want {
		t.Fatalf("少计：%s 的 calls want %d（live 3 + 归档 %d），got %d —— "+
			"SQL LIMIT 在归档合并之前截掉了它的 live 行使 live 计数被丢弃",
			target, want, archivedCalls, got.Calls)
	}
	t.Logf("OK: %s calls=%d (live 3 + archived %d), top-%d 第一名=%q",
		target, got.Calls, archivedCalls, limit, out[0].Skill)
}

func dumpMissStats(out []SkillStat) string {
	s := ""
	for _, o := range out {
		s += fmt.Sprintf("%s=%d ", o.Skill, o.Calls)
	}
	return s
}
