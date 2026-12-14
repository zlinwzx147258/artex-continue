package db

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

// F108 · Critical 修复的【独立】验证：裸词全文检索必须在真实 PostgreSQL 上执行成功。
//
// F103 的发现：db/asset_dsl.go 对数组字段把 ESCAPE 挂在了 EXISTS(...) 布尔表达式【之后】：
//
//	EXISTS (SELECT 1 FROM unnest(technologies) t(v) WHERE v ILIKE $1) ESCAPE '\'
//
// PostgreSQL 报 42601 syntax error at or near "ESCAPE"，于是任何裸词全文检索
// （QueryDSL / QueryDSLInScope / CountDSL，即 GET /api/assets?dsl=<裸词> 与 agent
// list_assets 的路径）整体 500。
//
// 为什么不能用 f95 的断言来"证明"修复：f95 用的是
// strings.Contains(where, `ESCAPE '\'`)，而这个子串被 9 个文本列分支（fullTextCols）
// 满足 —— 即 where 里即便 EXISTS 那一支是坏的，Contains 仍为真。**宽断言**。
//
// 本文件因此不复用任何字符串断言来证明"能跑"：它直接连真 PG，把裸词送进
// QueryDSL / QueryDSLInScope / CountDSL 三条生产路径。修复前这三条全部返回 42601。
//
// 红/绿实证（F108 已跑）：把 withExistsLikeEscape 换回旧形态
// （existsBody + ")" + ` ESCAPE '\'`）后本测试 3 条全部 FAIL，报错原文
// `ERROR: syntax error at or near "ESCAPE" (SQLSTATE 42601)`；恢复后全部 PASS。
func TestF108BareWordDSLExecutesOnPostgres(t *testing.T) {
	d, assets, _ := testSetup(t)
	t.Cleanup(func() { d.Close() })

	stamp := time.Now().UnixNano()
	marker := fmt.Sprintf("f108word%d", stamp)
	techMarker := fmt.Sprintf("f108tech%d", stamp)
	root := fmt.Sprintf("f108root%d.invalid", stamp)

	// 任务 + root_domain scope：让 QueryDSLInScope 真正有 scope 可判
	// （否则它退化成 QueryDSL，就测不到 with taskID 那条 SQL）。
	task, err := d.CreateTask("f108 bareword", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })
	if err := assets.upsertTaskScope(TaskScope{TaskID: task.ID, Kind: "root_domain", Domain: root}); err != nil {
		t.Fatalf("seed scope: %v", err)
	}

	// 行 1：只靠【文本列】命中裸词（page_title）。
	var textID int64
	if err := d.QueryRow(`INSERT INTO assets(type,domain,root_domain,page_title,task_ids,last_seen)
		VALUES('subdomain',$1,$2,$3,ARRAY[]::bigint[],now()) RETURNING id`,
		marker+"."+root, root, marker).Scan(&textID); err != nil {
		t.Fatalf("insert text row: %v", err)
	}
	// 行 2：domain/root_domain/page_title 都【不含】marker，只靠【数组列 technologies】
	// 命中 —— 这正是 F103 那条坏分支（withExistsLikeEscape）唯一能被走到的地方。
	var arrID int64
	if err := d.QueryRow(`INSERT INTO assets(type,domain,root_domain,technologies,task_ids,last_seen)
		VALUES('subdomain',$1,$2,ARRAY[$3]::text[],ARRAY[]::bigint[],now()) RETURNING id`,
		fmt.Sprintf("arr-%d.%s", stamp, root), root, marker).Scan(&arrID); err != nil {
		t.Fatalf("insert array row: %v", err)
	}
	// 行 3：只用于走数组字段的 `technology=` 分支（buildLeaf case "="），
	// 它的 technologies 里放的是另一个词，避免与前两条互相干扰。
	var techID int64
	if err := d.QueryRow(`INSERT INTO assets(type,domain,root_domain,technologies,task_ids,last_seen)
		VALUES('subdomain',$1,$2,ARRAY[$3]::text[],ARRAY[]::bigint[],now()) RETURNING id`,
		fmt.Sprintf("tech-%d.%s", stamp, root), root, techMarker).Scan(&techID); err != nil {
		t.Fatalf("insert tech row: %v", err)
	}
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM assets WHERE id=ANY($1::bigint[])`, []int64{textID, arrID, techID})
	})

	// 前置自检（防止本测试空转）：这条 SQL 就是修复前的形态。若它在当前 PG 上
	// 也能跑通，说明本测试无法区分修复前后的任何东西 —— 直接判失败。
	var dummy int
	if err := d.QueryRow(
		`SELECT 1 FROM assets WHERE EXISTS (SELECT 1 FROM unnest(technologies) t(v) WHERE v ILIKE $1) ESCAPE '\' LIMIT 1`,
		"%f108nevermatch%").Scan(&dummy); err == nil {
		t.Fatal("前置自检失败：修复前的坏 SQL 形态在本 PG 上竟然能执行 —— 本测试无判别力")
	} else if !strings.Contains(err.Error(), "42601") {
		t.Fatalf("前置自检：坏形态应报 42601，实得 %v", err)
	}

	// ① QueryDSL：GET /api/assets?dsl=<裸词> 的路径。
	got, err := assets.QueryDSL(marker, "", 0, 50, 0)
	if err != nil {
		t.Fatalf("QueryDSL(裸词) 在真 PG 上失败（修复前即为 42601）: %v", err)
	}
	if !hasAssetID(got, textID) {
		t.Fatalf("QueryDSL(裸词) 未返回文本列命中行 %d", textID)
	}

	// ② 数组列分支自身：EXISTS(... ESCAPE ...) 那条（技术栈里含 marker 的行）。
	arrHits, err := assets.QueryDSL(marker, "", 0, 50, 0)
	if err != nil {
		t.Fatalf("QueryDSL(裸词) 第二次调用失败: %v", err)
	}
	if !hasAssetID(arrHits, arrID) {
		t.Fatalf("裸词未命中数组列里的 %q（行 %d）：EXISTS 分支没被执行到", techMarker, arrID)
	}

	// ③ 数组字段的 DSL 分支（buildLeaf 的 case "=" → withExistsLikeEscape 第三个调用点）。
	techHits, err := assets.QueryDSL("technology="+techMarker, "", 0, 50, 0)
	if err != nil {
		t.Fatalf("QueryDSL(technology=…) 在真 PG 上失败: %v", err)
	}
	if len(techHits) != 1 || techHits[0].ID != techID {
		t.Fatalf("technology=… 命中 %v，want 恰好 [%d]", assetIDs(techHits), techID)
	}
	// 同一分支的镜像列，确认第三个调用点（参数化 col）也走对了。
	if hits, err := assets.QueryDSL("bound_domains="+techMarker, "", 0, 50, 0); err != nil {
		t.Fatalf("QueryDSL(bound_domains=…) 在真 PG 上失败: %v", err)
	} else if len(hits) != 0 {
		t.Fatalf("bound_domains=… 命中 %v，want 0（该行只填了 technologies）", assetIDs(hits))
	}

	// ④ CountDSL：分页计数走的是同一段 where（同样带 EXISTS 分支）。
	n, err := assets.CountDSL(marker, "", 0)
	if err != nil {
		t.Fatalf("CountDSL(裸词) 在真 PG 上失败: %v", err)
	}
	if n != 2 {
		t.Fatalf("CountDSL(裸词) = %d, want 2（文本列 1 + 数组列 1）", n)
	}

	// ⑤ QueryDSLInScope：agent list_assets 的路径（$1 被 scope 占用，DSL 从 $2 起 ——
	// 占位符偏移是另一个只在真执行时才暴露的风险面）。
	scoped, err := assets.QueryDSLInScope(marker, "", task.ID, 50, 0)
	if err != nil {
		t.Fatalf("QueryDSLInScope(裸词, taskID) 在真 PG 上失败: %v", err)
	}
	if !hasAssetID(scoped, textID) || !hasAssetID(scoped, arrID) {
		t.Fatalf("QueryDSLInScope 漏行: got=%v want 含 [%d %d]", assetIDs(scoped), textID, arrID)
	}
	// 越界行不得泄漏进来（scope 仍然生效）。
	if len(scoped) != 2 {
		t.Fatalf("QueryDSLInScope 返回 %d 行，want 2", len(scoped))
	}
}

// TestF108ArrayExistsEscapeStaysInsideParens 是【结构断言】：不依赖 PG，纯 SQL 文本，
// 但比 f95 的 Contains 严 —— 它要求 ESCAPE 出现在每个 EXISTS(...) 的括号【之内】。
//
// 保留 db/f95_dsl_escape_test.go 的全部既有断言不动（那是别的组的），这里只【加】。
func TestF108ArrayExistsEscapeStaysInsideParens(t *testing.T) {
	cases := []struct {
		dsl  string
		want int // 期望的 EXISTS(...) 个数
	}{
		{`f108tok`, 2},              // 裸词：technologies + bound_domains 两处
		{`technology=f108tok`, 1},   // 数组字段 "=" 分支
		{`technologies=f108tok`, 1}, // 同一分支的别名
		{`tech=f108tok`, 1},         // 同一分支的别名
		{`technology=f108tok AND port>0`, 1},
		{`technology=f108tok OR domain=x.io`, 1},
		{`domain=a.io OR technology=f108tok`, 1},
	}
	for _, c := range cases {
		where, _ := dslWhere(t, c.dsl)
		if n := strings.Count(where, "EXISTS ("); n != c.want {
			t.Fatalf("%s: EXISTS 个数 = %d, want %d\n%s", c.dsl, n, c.want, where)
		}
		// 修复前的形态：ESCAPE 紧跟在一个右括号之后（挂在布尔表达式上）。
		if strings.Contains(where, `) ESCAPE '\'`) {
			t.Fatalf("%s: ESCAPE 挂在 EXISTS(...) 之后而非 ILIKE 右操作数之后（F103 Critical 形态）:\n%s", c.dsl, where)
		}
		assertEscapeInsideEveryExists(t, c.dsl, where)
	}
}

// assertEscapeInsideEveryExists 对 where 里每个 "EXISTS (" 做括号配对，要求配对的
// 括号体内含 ESCAPE '\'。这直接把"ESCAPE 在 EXISTS 括号内"这条契约钉死，
// 而不是靠那个被 9 个文本列分支满足的子串。
func assertEscapeInsideEveryExists(t *testing.T, dsl, where string) {
	t.Helper()
	const marker = "EXISTS ("
	for i := 0; ; {
		j := strings.Index(where[i:], marker)
		if j < 0 {
			return
		}
		open := i + j + len(marker) - 1 // 指向 '('
		depth, end := 0, -1
		for k := open; k < len(where); k++ {
			switch where[k] {
			case '(':
				depth++
			case ')':
				depth--
				if depth == 0 {
					end = k
				}
			}
			if end >= 0 {
				break
			}
		}
		if end < 0 {
			t.Fatalf("%s: EXISTS( 没有配对右括号:\n%s", dsl, where)
		}
		if body := where[open+1 : end]; !strings.Contains(body, `ESCAPE '\'`) {
			t.Fatalf("%s: EXISTS 括号内缺 ESCAPE（裸 ILIKE 模式里 %%/_/\\\\ 会被当元字符，且尾随 \\ 会让 PG 报错）: %q", dsl, body)
		}
		i = end + 1
	}
}

func hasAssetID(list []*Asset, id int64) bool {
	for _, a := range list {
		if a.ID == id {
			return true
		}
	}
	return false
}

func assetIDs(list []*Asset) []int64 {
	out := make([]int64, 0, len(list))
	for _, a := range list {
		out = append(out, a.ID)
	}
	return out
}
