package db

import (
	"strconv"
	"strings"
	"testing"
	"time"
)

// TestF75ToolStatsScopesResultsToSameExploration 锁住 OCR 缺陷 15 的另一半。
//
// tool_use_id 是上游模型生成的调用 ID，没有唯一约束，跨 exploration 完全可能重名。
// ToolStats 的 LEFT JOIN 此前只按 tool_use_id 配对，于是探索记录 A 里成功的调用
// 会被探索记录 B 里同名 tool_use_id 的失败 result 算成 errors；反过来也一样（查
// A 的错误统计时把 B 的失败算进来）。triggers.go 的同类 JOIN 与 ListCommands 的
// LATERAL（缺陷 16）都显式带了 exploration_id，只有这里漏了。
func TestF75ToolStatsScopesResultsToSameExploration(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	uniq := time.Now().UnixNano()
	toolUse := "f75-shared-" + strings.Repeat("y", 6)

	newTaskExp := func(label string) int64 {
		tk, err := d.CreateTask(label, "目标", nil, 0, 0)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = d.DeleteTask(tk.ID) })
		var eid int64
		if err := d.QueryRow(`SELECT exploration_id FROM tasks WHERE id=$1`, tk.ID).Scan(&eid); err != nil {
			t.Fatal(err)
		}
		return eid
	}

	// 两条探索记录复用同一个 tool_use_id。marker 只出现在 detail 里，
	// 用它把统计范围收敛到本用例自己的行。
	marker := "f75marker" + strconv.FormatInt(uniq, 10)
	eidA := newTaskExp("F75 A 干净调用")
	eidB := newTaskExp("F75 B 同名失败调用")

	if _, err := d.Exec(`INSERT INTO activity(exploration_id, kind, tool, tool_use_id, detail)
VALUES($1,'tool_use','Bash',$2,$3)`, eidA, toolUse, "echo "+marker); err != nil {
		t.Fatal(err)
	}
	// A 自己的 result 是成功的。
	if _, err := d.Exec(`INSERT INTO activity(exploration_id, kind, tool_use_id, detail, is_error)
VALUES($1,'tool_result',$2,$3,false)`, eidA, toolUse, "result-A-"+marker); err != nil {
		t.Fatal(err)
	}
	// B 里同名 tool_use_id 的失败 result：旧实现会把它算成 A 的错误。
	if _, err := d.Exec(`INSERT INTO activity(exploration_id, kind, tool_use_id, detail, is_error)
VALUES($1,'tool_result',$2,$3,true)`, eidB, toolUse, "result-B-"+marker); err != nil {
		t.Fatal(err)
	}

	stats, err := d.ToolStats(&eidA, marker)
	if err != nil {
		t.Fatal(err)
	}
	var found bool
	for _, s := range stats {
		if s.Total == 0 {
			continue
		}
		found = true
		if s.Errors != 0 {
			t.Fatalf("A 的工具统计 errors=%d, want 0（B 里同名 tool_use_id 的失败 result 被串算进来了）: %+v", s.Errors, s)
		}
	}
	if !found {
		t.Fatalf("未统计到本用例的 tool_use 行（过滤条件 marker=%q 未命中）", marker)
	}
}

// TestF75RecomputeAttributionMatchesNormalizeICP 锁住 OCR 缺陷 18。
//
// Go 侧 NormalizeICP 用 unicode.IsSpace 删除空白（含 NBSP U+00A0、全角空格
// U+3000），而 SQL 侧原先写 `[[:space:]]` —— PostgreSQL 的 POSIX 类只认 ASCII
// 空白，NBSP/全角空格都不匹配。后果是插入资产时能按 ICP 归属，随后
// RecomputeAttribution 用另一套规则重算，同一个值匹配不上，资产被清空且再也
// 无法重新归属（用户看到的是「范围规则忽然失效」）。
//
// 断言的是本例最关心的一致性：一条带全角空格的 ICP 资产，在重算之后仍然归属。
func TestF75RecomputeAttributionMatchesNormalizeICP(t *testing.T) {
	d, err := Open(testDSN(t))
	if err != nil {
		f178DBUnavailable(t, err)
	}
	t.Cleanup(func() { d.Close() })

	var startMaxCompany int64
	if err := d.QueryRow(`SELECT COALESCE(MAX(id),0) FROM companies`).Scan(&startMaxCompany); err != nil {
		t.Fatal(err)
	}
	var startMax int64
	if err := d.QueryRow(`SELECT COALESCE(MAX(id),0) FROM assets`).Scan(&startMax); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM company_scope WHERE company_id > $1`, startMaxCompany)
		_, _ = d.Exec(`DELETE FROM companies WHERE id > $1`, startMaxCompany)
		_, _ = d.Exec(`DELETE FROM assets WHERE id > $1`, startMax)
	})

	cs := d.Companies()
	as := d.Assets()

	// ICP 里嵌一个全角空格：NormalizeICP 会删掉它，SQL 侧的 [[:space:]] 不会。
	// 后半段取时间戳，保证每次运行都是新的 ICP（company_scope 上有唯一约束）。
	icpRaw := "京ICP备" + strconv.FormatInt(time.Now().UnixNano(), 10) + "\u3000号"

	companyName := "F75ICP " + strconv.FormatInt(time.Now().UnixNano(), 10)
	cid, _, err := cs.UpsertCompany(companyName, "")
	if err != nil {
		t.Fatalf("UpsertCompany: %v", err)
	}
	// kind=icp 的结构化写入会把值走 NormalizeICP 归一化。
	if _, _, _, errs, err := cs.AddScopeInputsChecked(cid, []ScopeInput{{Kind: "icp", Value: icpRaw}}, "f75 test"); err != nil {
		t.Fatalf("AddScopeInputs: %v", err)
	} else if len(errs) > 0 {
		t.Fatalf("添加 ICP 范围失败: %v", errs)
	}

	domain := "f75icp-" + strconv.FormatInt(time.Now().UnixNano(), 10) + ".com"
	assetID, err := as.UpsertRootDomain(UpsertRootDomainReq{Domain: domain, ICP: icpRaw})
	if err != nil {
		t.Fatalf("UpsertRootDomain: %v", err)
	}

	mustOwner := func(stage string) {
		var got *int64
		if err := d.QueryRow(`SELECT company_id FROM assets WHERE id=$1`, assetID).Scan(&got); err != nil {
			t.Fatalf("%s: %v", stage, err)
		}
		if got == nil || *got != cid {
			t.Fatalf("%s: company_id=%v, want %d（ICP 空白归一化两侧不一致）", stage, got, cid)
		}
	}
	// 插入路径走 Go 归一化，必须归属。
	mustOwner("插入时")

	// 重算路径走 SQL；这正是缺陷 18 里失配的那一步。
	if err := cs.RecomputeAttribution(); err != nil {
		t.Fatalf("RecomputeAttribution: %v", err)
	}
	mustOwner("重算后")
}
