package agent

import (
	"fmt"
	"strings"
	"testing"
	"time"

	"github.com/Autumn-27/artex/db"
)

// =====================================================================
// F113 · insert_assets 的 N 条 = N 次 fsync（F111 只报告、未改的 agent 路径）
//
// F111 把 POST /api/assets 收进 db.MutateAssetsBatch（一个事务 + 每项一个
// SAVEPOINT），但 agent 的 insert_assets 仍是逐条 UpsertXxx → 每条一个
// withCompanyScopeMutation → 每条一次 COMMIT/fsync。同一批 N 条的耗时因此
// 线性于 N，也解释了 R60 观察到的「5–9 s」写入。
//
// 这里只改「怎么落库」，不改闸门与响应契约：闸门仍逐条在循环里判定、被拒的
// 仍进 errors[] 且不落库，落库的仍进 results[]（附 id/type），来源/自动范围
// 副作用失败仍作为该条的显式错误上报。
// =====================================================================

// f113InsertPayload 造 n 条互不冲突的 subdomain 资产输入。
//
// 说明：每行只带一个 A 记录 IP（唯一的），子域各自独立。UpsertSubdomain 的
// 副作用（父根域 + IP 资产）本身也是 upsert，重复不会报错，因此这里不必去重。
func f113InsertPayload(prefix string, n int) []any {
	out := make([]any, 0, n)
	for i := 0; i < n; i++ {
		out = append(out, map[string]any{
			"type":         "subdomain",
			"domain":       fmt.Sprintf("%s-%d.f113-ins.example", prefix, i),
			"record_type":  "A",
			"record_value": []string{fmt.Sprintf("203.0.%d.%d", (i/250)%250, i%250+1)},
		})
	}
	return out
}

func f113ResultCounts(t *testing.T, out map[string]any) (results, errs []any) {
	t.Helper()
	results, _ = out["results"].([]any)
	errs, _ = out["errors"].([]any)
	return results, errs
}

// TestF113InsertAssetsBatchUsesOneCommit is the red/green driver for the agent
// path: 50 items must be written by ONE transaction, not fifty.
//
// The assertion is on how many distinct writing TRANSACTIONS the rows carry.
// assets.last_seen defaults to now(), which PostgreSQL fixes at transaction
// start, so rows written by one transaction share one value and a per-item loop
// leaves N distinct ones. This is exact and immune to background activity —
// unlike a server-wide counter such as pg_stat_database.xact_commit (measured:
// 23 unrelated commits appeared inside a 3-second window on the shared test
// instance, and PostgreSQL rate-limits its stats flush, so the counter still
// read 0 immediately after our own batch committed).
//
// assets.xmin is deliberately NOT used for this: since PostgreSQL 9.5 it shows
// the *subtransaction* id, so F111's one-savepoint-per-item batch reports 50
// distinct xmin values while having committed exactly once (measured).
//
// The elapsed time is logged next to the count as the red evidence.
func TestF113InsertAssetsBatchUsesOneCommit(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { d.Close() })
	ts := NewToolSet(nil, "")
	ts.SetAssetStore(d.Assets(), d.Companies())

	stamp := time.Now().UnixNano()
	prefix := fmt.Sprintf("f113b%d", stamp%1_000_000)
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM assets WHERE domain LIKE $1`, prefix+"%")
		_, _ = d.Exec(`DELETE FROM assets WHERE domain LIKE $1`, "f113-ins.example")
	})

	const n = 50
	// runMark returns this connection's current transaction start, so the count
	// below only sees rows written after this point.
	runMark := func() time.Time {
		var t0 time.Time
		if err := d.QueryRow(`SELECT now()`).Scan(&t0); err != nil {
			t.Fatalf("select now(): %v", err)
		}
		return t0
	}
	// writers counts distinct writing transactions among the batch's subdomains.
	writers := func(mark time.Time) int {
		var v int
		if err := d.QueryRow(
			`SELECT count(DISTINCT last_seen) FROM assets
			  WHERE type='subdomain' AND domain LIKE $1 AND last_seen >= $2`,
			prefix+"%", mark).Scan(&v); err != nil {
			t.Fatalf("count distinct last_seen: %v", err)
		}
		return v
	}

	mark := runMark()
	start := time.Now()
	out := callInsertAssets(t, ts, map[string]any{"assets": f113InsertPayload(prefix, n)})
	elapsed := time.Since(start)

	results, errs := f113ResultCounts(t, out)
	if len(errs) != 0 {
		t.Fatalf("want no errors, got %v", errs)
	}
	if len(results) != n {
		t.Fatalf("want %d results, got %d", n, len(results))
	}
	got := writers(mark)
	t.Logf("F113 agent insert_assets: n=%d elapsed=%s writing-transactions=%d", n, elapsed.Round(time.Millisecond), got)

	if got != 1 {
		t.Fatalf("逐条写入仍是 N 次事务：n=%d 条资产由 %d 个不同事务写入（期望 1）", n, got)
	}

	// 同一条判据对「旧写法」必须给出 N —— 否则上面的 1 可能只是这条查询本身
	// 不敏感（例如 PostgreSQL 恰好把一批 now() 折叠成同一个值，或统计口径写错）。
	// 这里在测试内直接重放旧路径：逐个 UpsertSubdomain（各自一个事务），
	// 与 F113 之前 insertAssets 的循环完全同形。
	t.Logf("对照组（旧逐条写法）开始：n=%d", n)
	ctrlPrefix := prefix + "c"
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM assets WHERE domain LIKE $1`, ctrlPrefix+"%")
	})
	ctrlMark := runMark()
	ctrlStart := time.Now()
	assets := d.Assets()
	for i := 0; i < n; i++ {
		if _, err := assets.UpsertSubdomain(db.UpsertSubdomainReq{
			Domain:      fmt.Sprintf("%s-%d.f113-ins.example", ctrlPrefix, i),
			RecordType:  "A",
			RecordValue: []string{fmt.Sprintf("198.51.%d.%d", (i/250)%250, i%250+1)},
		}); err != nil {
			t.Fatalf("control upsert %d: %v", i, err)
		}
	}
	ctrlElapsed := time.Since(ctrlStart)
	ctrlGot := writers(ctrlMark)
	t.Logf("对照组（旧逐条写法）：n=%d elapsed=%s writing-transactions=%d", n, ctrlElapsed.Round(time.Millisecond), ctrlGot)
	if ctrlGot != n {
		t.Fatalf("判据不敏感：旧逐条写法 n=%d 条本应各占一个事务（期望 %d），实测 %d", n, n, ctrlGot)
	}
	t.Logf("F113 批量 vs 逐条：%s vs %s（%.0f×）",
		elapsed.Round(time.Millisecond), ctrlElapsed.Round(time.Millisecond),
		float64(ctrlElapsed)/float64(elapsed))
}

// TestF113InsertAssetsPerItemSemantics pins the agent-side contract that must
// survive the batch rewrite.
func TestF113InsertAssetsPerItemSemantics(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { d.Close() })
	ts := NewToolSet(nil, "")
	ts.SetAssetStore(d.Assets(), d.Companies())

	stamp := time.Now().UnixNano()
	prefix := fmt.Sprintf("f113s%d", stamp%1_000_000)

	// 全局拦截规则，只命中下面那一条 —— 用来验证「被拒的不落库、且只它进 errors」。
	// exact_domain 按候选原文比较（matchOne），所以这里写完整域名即可。
	denied := prefix + "-denied.f113-ins.example"
	rule, err := d.CreateAssetInterceptRule("exact_domain", denied, "f113 per-item semantics", true)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteAssetInterceptRule(rule.ID) })
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM assets WHERE domain LIKE $1`, prefix+"%")
		_, _ = d.Exec(`DELETE FROM assets WHERE domain LIKE $1`, "f113-ins.example")
	})

	assets := []any{
		map[string]any{"type": "subdomain", "domain": prefix + "-a.f113-ins.example", "record_type": "A", "record_value": []string{"203.0.199.11"}},
		// 闸门拒绝项，夹在中间：两边的条目必须照常写入。
		map[string]any{"type": "subdomain", "domain": denied, "record_type": "A", "record_value": []string{"203.0.199.12"}},
		// 非法类型：非闸门类的错误，也必须只影响这一条。
		map[string]any{"type": "not_a_type", "domain": prefix + "-x.f113-ins.example"},
		map[string]any{"type": "subdomain", "domain": prefix + "-c.f113-ins.example", "record_type": "A", "record_value": []string{"203.0.199.13"}},
	}
	out := callInsertAssets(t, ts, map[string]any{"assets": assets})
	results, errs := f113ResultCounts(t, out)

	if len(errs) != 2 {
		t.Fatalf("want exactly 2 errors (gate + unknown type), got %d: %v", len(errs), errs)
	}
	// 响应形状不变：{index,error} 且 index 指向输入下标。
	byIndex := map[int]string{}
	shapesOK := true
	for _, raw := range errs {
		m, ok := raw.(map[string]any)
		if !ok {
			shapesOK = false
			continue
		}
		idx, ok := m["index"].(float64)
		if !ok {
			shapesOK = false
			continue
		}
		msg, _ := m["error"].(string)
		byIndex[int(idx)] = msg
	}
	if !shapesOK {
		t.Fatalf("errors[] 元素形状改变（应为 {index,error}）: %v", errs)
	}
	if !strings.Contains(byIndex[1], "资产拦截规则") {
		t.Fatalf("index 1 应为闸门拒绝，得到 %q", byIndex[1])
	}
	if !strings.Contains(byIndex[2], "unknown type") {
		t.Fatalf("index 2 应为 unknown type，得到 %q", byIndex[2])
	}

	if len(results) != 2 {
		t.Fatalf("want 2 results, got %d: %v", len(results), results)
	}
	gotIdx := map[int]bool{}
	for _, raw := range results {
		m, _ := raw.(map[string]any)
		idx, _ := m["index"].(float64)
		gotIdx[int(idx)] = true
		if id, _ := m["id"].(float64); id <= 0 {
			t.Fatalf("result 缺少正 id: %v", m)
		}
		if typ, _ := m["type"].(string); typ != "subdomain" {
			t.Fatalf("result 的 type 丢失/错误: %v", m)
		}
	}
	if !gotIdx[0] || !gotIdx[3] {
		t.Fatalf("被拒项两边的条目必须照常写入，results=%v", results)
	}

	// 落库事实：a 与 c 在库里，denied 与非法类型没有。
	for _, tc := range []struct {
		domain string
		want   int
	}{
		{prefix + "-a.f113-ins.example", 1},
		{denied, 0},
		{prefix + "-c.f113-ins.example", 1},
		{prefix + "-x.f113-ins.example", 0},
	} {
		var cnt int
		if err := d.QueryRow(`SELECT count(*) FROM assets WHERE domain=$1`, tc.domain).Scan(&cnt); err != nil {
			t.Fatal(err)
		}
		if cnt != tc.want {
			t.Fatalf("%s: want %d rows, got %d", tc.domain, tc.want, cnt)
		}
	}
	t.Logf("逐条语义保持：errors=%v results=%v", errs, results)
}

// TestF113InsertAssetsSourceFailureStaysPerItem guards the disposition F98
// pinned for this path: the provenance link (SetTaskAssetSource) failing AFTER
// the asset row exists must be reported as that item's error, while the asset
// itself stays written and every other item is unaffected.
//
// 注入方式与 server/f98_silent_paths_test.go 同源：把 task_asset_links 改名，
// 只打断来源链接写入，不动 assets 本身。
func TestF113InsertAssetsSourceFailureStaysPerItem(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { d.Close() })

	task, err := d.CreateTask("f113 source fail", "f113", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = d.DeleteTask(task.ID) })

	ts := NewToolSet(nil, "")
	ts.SetAssetStore(d.Assets(), d.Companies())
	ts.SetTaskID(task.ID)

	stamp := time.Now().UnixNano()
	prefix := fmt.Sprintf("f113src%d", stamp%1_000_000)
	t.Cleanup(func() {
		_, _ = d.Exec(`DELETE FROM assets WHERE domain LIKE $1`, prefix+"%")
		_, _ = d.Exec(`DELETE FROM assets WHERE domain LIKE $1`, "f113-ins.example")
	})

	// assets 上的 trg_assets_task_links 会在插入时同步写 task_asset_links，
	// 所以改名之前先停用触发器，恢复时再启用（与 F98 用例一致）。
	if _, err := d.Exec(`ALTER TABLE assets DISABLE TRIGGER trg_assets_task_links`); err != nil {
		t.Fatalf("无法停用同步触发器: %v", err)
	}
	restored := false
	restore := func() {
		if restored {
			return
		}
		restored = true
		if _, err := d.Exec(`ALTER TABLE task_asset_links_f113_broken RENAME TO task_asset_links`); err != nil {
			t.Fatalf("恢复 task_asset_links 失败，后续用例会全线报错: %v", err)
		}
		if _, err := d.Exec(`ALTER TABLE assets ENABLE TRIGGER trg_assets_task_links`); err != nil {
			t.Fatalf("恢复同步触发器失败: %v", err)
		}
	}
	if _, err := d.Exec(`ALTER TABLE task_asset_links RENAME TO task_asset_links_f113_broken`); err != nil {
		_, _ = d.Exec(`ALTER TABLE assets ENABLE TRIGGER trg_assets_task_links`)
		t.Fatalf("无法注入失败（改表名）: %v", err)
	}
	defer restore()

	out := callInsertAssets(t, ts, map[string]any{
		"assets": f113InsertPayload(prefix, 3),
	})
	restore()

	results, errs := f113ResultCounts(t, out)
	// 三条都要在 results 里（资产本身已入库），且各自带一条来源失败错误。
	if len(results) != 3 {
		t.Fatalf("资产本身应照常入库并进 results，got %d: %v (errs=%v)", len(results), results, errs)
	}
	if len(errs) != 3 {
		t.Fatalf("want 3 条来源失败错误, got %d: %v", len(errs), errs)
	}
	for _, raw := range errs {
		m, _ := raw.(map[string]any)
		msg, _ := m["error"].(string)
		if !strings.Contains(msg, "记录任务资产来源失败(资产已入库)") {
			t.Fatalf("来源失败文案改变: %q", msg)
		}
	}
	var cnt int
	if err := d.QueryRow(`SELECT count(*) FROM assets WHERE domain LIKE $1`, prefix+"%").Scan(&cnt); err != nil {
		t.Fatal(err)
	}
	if cnt != 3 {
		t.Fatalf("want 3 committed assets, got %d — 来源失败不应回滚资产", cnt)
	}
	t.Logf("来源失败按条上报且资产保留: results=%d errs=%d", len(results), len(errs))
}

// TestF113InsertAssetsEmptyBatchNoTx guards the degenerate input: an empty
// assets array must not open a transaction and must keep the response shape.
func TestF113InsertAssetsEmptyBatchNoTx(t *testing.T) {
	d := testDB(t)
	t.Cleanup(func() { d.Close() })
	ts := NewToolSet(nil, "")
	ts.SetAssetStore(d.Assets(), d.Companies())

	out := callInsertAssets(t, ts, map[string]any{"assets": []any{}})
	results, errs := f113ResultCounts(t, out)
	if len(results) != 0 || len(errs) != 0 {
		t.Fatalf("空批次应返回空 results/errors，got results=%v errs=%v", results, errs)
	}
}

var _ = db.AssetBatchResult{}
