package db

import (
	"strings"
	"testing"
)

// TestF58ListCommandsDedupesRepeatedToolResults 锁住 OCR 缺陷 16。
//
// activity.tool_use_id 没有唯一约束（idx_act_tool_call 是普通索引），同一个
// tool_use 可以有多条 tool_result。旧的 LEFT JOIN 让 data 查询按「连结后行数」
// 返回：一页出现重复记录、实际覆盖条数少于 size；而 total 数的是 tool_use 行数，
// 于是 total 与实际可翻页行数对不上（前端页数多出来、尾部数据翻不到）。
// 这里断言「一个 tool_use 只出现一次」且 total 与返回条数口径一致。
func TestF58ListCommandsDedupesRepeatedToolResults(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	tk, err := d.CreateTask("F58 ListCommands 去重", "目标", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(tk.ID) })
	var eid int64
	if err := d.QueryRow(`SELECT exploration_id FROM tasks WHERE id=$1`, tk.ID).Scan(&eid); err != nil {
		t.Fatal(err)
	}

	const toolUse = "f58-dedupe-tooluse"
	marker := strings.Repeat("x", 8)
	// 一个 tool_use + 三条 tool_result。
	if _, err := d.Exec(`INSERT INTO activity(exploration_id, kind, tool, tool_use_id, detail)
VALUES($1,'tool_use','Bash',$2,$3)`, eid, toolUse, "echo "+marker); err != nil {
		t.Fatal(err)
	}
	for i := 0; i < 3; i++ {
		if _, err := d.Exec(`INSERT INTO activity(exploration_id, kind, tool_use_id, detail, is_error)
VALUES($1,'tool_result',$2,$3,$4)`, eid, toolUse, "result-"+marker, i == 2); err != nil {
			t.Fatal(err)
		}
	}

	recs, total, err := d.ListCommands(&eid, marker, 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	if total != 1 {
		t.Fatalf("total=%d, want 1（应数 tool_use 行数，而不是连结后的行数）", total)
	}
	if len(recs) != 1 {
		t.Fatalf("返回 %d 条，want 1（同一条 tool_use 因多条 result 被重复返回）", len(recs))
	}
	// 取的是最新一条 result，并保留其 is_error。
	if !recs[0].IsError {
		t.Fatalf("应取最新一条 tool_result（is_error=true），got %+v", recs[0])
	}
}

// TestF58ListCommandsScopesResultToSameExploration 锁住同一缺陷的另一半：
// tool_use_id 由模型生成，跨任务重名时会串到别的探索记录上，把无关任务的输出
// 挂到这条命令下面。补上 r.exploration_id = u.exploration_id 后不得错配。
func TestF58ListCommandsScopesResultToSameExploration(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	mk := func(title, detail string) (int64, int64) {
		t.Helper()
		tk, err := d.CreateTask(title, "目标", nil, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.DeleteTask(tk.ID) })
		var eid int64
		if err := d.QueryRow(`SELECT exploration_id FROM tasks WHERE id=$1`, tk.ID).Scan(&eid); err != nil {
			t.Fatal(err)
		}
		if _, err := d.Exec(`INSERT INTO activity(exploration_id, kind, tool, tool_use_id, detail)
VALUES($1,'tool_use','Bash',$2,$3)`, eid, "f58-shared-id", detail); err != nil {
			t.Fatal(err)
		}
		return tk.ID, eid
	}
	_, eidA := mk("F58 跨任务错配A", "cmd-A-f58marker")
	_, eidB := mk("F58 跨任务错配B", "cmd-B-f58marker")
	// 两条 tool_use 共用一个 tool_use_id，只在 B 里写一条 result。
	if _, err := d.Exec(`INSERT INTO activity(exploration_id, kind, tool_use_id, detail, is_error)
VALUES($1,'tool_result',$2,$3,true)`, eidB, "f58-shared-id", "RESULT-B-ONLY"); err != nil {
		t.Fatal(err)
	}

	recsA, _, err := d.ListCommands(&eidA, "cmd-A-f58marker", 0, 50)
	if err != nil {
		t.Fatal(err)
	}
	if len(recsA) != 1 {
		t.Fatalf("A 返回 %d 条", len(recsA))
	}
	if strings.Contains(recsA[0].Output, "RESULT-B-ONLY") {
		t.Fatalf("A 的命令串到了 B 的 tool_result（跨任务错配）: %+v", recsA[0])
	}
	if recsA[0].IsError {
		t.Fatalf("A 不该继承 B 的 is_error")
	}
}
