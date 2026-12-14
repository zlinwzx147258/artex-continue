package server

import (
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	pgdb "github.com/Autumn-27/artex/db"
)

// =====================================================================
// F18 · 资产闸门「规则加载失败 → 拒绝写入」失败路径测试
//
// R11：agent/b1_asset_gate_test.go 的注释明说「失败加载路径由代码审查保证」，
// 也就是这条 fail-closed 安全边界此前【没有任何测试】。本文件为每个入口补上
// 失败注入，并断言失败时数据库里【0 行】（只断言「返回了错误」不足以证明
// 没有副作用）。
//
// 注入方式（为什么不是 pg.Close()）：
//   pg.Close() 会让整个句柄失效——写入也会一起失败，于是测试无法区分
//   「闸门拒绝了写入」和「整条写入路径本来就断了」，一个把闸门删掉的实现
//   同样能通过。这里改为让【只有规则读取】失败：被测句柄用
//   statement_timeout=1500ms 打开，另一个健康会话持 ACCESS EXCLUSIVE 锁住
//   规则表。于是规则 SELECT 以 57014 失败（fail-closed 触发），而
//   assets / tasks 等【其它表】的读写照常成功——0 行就一定是闸门拦下的。
// =====================================================================

// f18GateRuleFailure 让被测句柄上的闸门规则读取失败，同时保持其余写路径可用。
type f18GateRuleFailure struct {
	t        *testing.T
	db       *pgdb.DB // 被测句柄：statement_timeout=1500ms
	keeper   *sql.DB  // 健康会话：持锁
	conn     *sql.Conn
	tx       *sql.Tx
	released bool
}

func newF18GateRuleFailure(t *testing.T) *f18GateRuleFailure {
	t.Helper()
	dsn, _, err := pgdb.DSN()
	if err != nil {
		f169DBUnavailable(t, err)
	}
	joiner := "?"
	if strings.Contains(dsn, "?") {
		joiner = "&"
	}
	// 直接 sql.Open 而不是 pgdb.Open：测试库的 schema 已由 NewManager 应用过，
	// 这里只需要一个「部分降级」的句柄，不需要（也不该）重跑一遍 schema 迁移。
	sqlDB, err := sql.Open("pgx", dsn+joiner+"options=-c%20statement_timeout%3D1500")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	if err := sqlDB.Ping(); err != nil {
		_ = sqlDB.Close()
		f169DBUnavailable(t, err)
	}
	keeper, err := sql.Open("pgx", dsn)
	if err != nil {
		_ = sqlDB.Close()
		f169DBUnavailable(t, err)
	}
	if err := keeper.Ping(); err != nil {
		_ = sqlDB.Close()
		_ = keeper.Close()
		f169DBUnavailable(t, err)
	}
	f := &f18GateRuleFailure{t: t, db: &pgdb.DB{DB: sqlDB}, keeper: keeper}
	t.Cleanup(f.close)
	return f
}

// hold 锁住给定规则表，使被测句柄上的读取超时而失败。表名都是测试里的字面量。
func (f *f18GateRuleFailure) hold(tables ...string) {
	f.t.Helper()
	ctx := context.Background()
	conn, err := f.keeper.Conn(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		_ = conn.Close()
		f.t.Fatal(err)
	}
	for _, table := range tables {
		if _, err := tx.ExecContext(ctx, `LOCK TABLE `+table+` IN ACCESS EXCLUSIVE MODE`); err != nil {
			_ = tx.Rollback()
			_ = conn.Close()
			f.t.Fatal(err)
		}
	}
	f.conn, f.tx = conn, tx
}

// release 放锁但保留句柄，便于同一个测试里做「解锁后正常写入」的对照。
func (f *f18GateRuleFailure) release() {
	if f == nil || f.released {
		return
	}
	f.released = true
	if f.tx != nil {
		_ = f.tx.Rollback()
	}
	if f.conn != nil {
		_ = f.conn.Close()
	}
}

func (f *f18GateRuleFailure) close() {
	f.release()
	if f.keeper != nil {
		_ = f.keeper.Close()
	}
	if f.db != nil {
		_ = f.db.Close()
	}
}

// f18SwapDB 把降级句柄装进 Manager，覆盖走 m.pg 的入口（HTTP handler）
// 与走 m.assets 的入口（seed / createTask 的 s.m.Assets()）。t.Cleanup 是 LIFO，
// 这里注册的还原会先于 m.Close() 执行。
func f18SwapDB(t *testing.T, m *Manager, f *f18GateRuleFailure) {
	t.Helper()
	originalPG, originalAssets := m.pg, m.assets
	m.pg = f.db
	m.assets = f.db.Assets()
	t.Cleanup(func() {
		m.pg = originalPG
		m.assets = originalAssets
	})
}

// f18AssertGateLoadRefusal 断言拒绝信息确实来自闸门的规则加载失败。
// 只断言「有错误」不够：任何 500（例如连接断了）都能满足它。
func f18AssertGateLoadRefusal(t *testing.T, got string) {
	t.Helper()
	if !strings.Contains(got, "资产闸门") {
		t.Fatalf("拒绝信息未指明是资产闸门: %q", got)
	}
	if !strings.Contains(got, "拦截规则") {
		t.Fatalf("拒绝信息未说明规则加载失败: %q", got)
	}
}

func f18AssetRows(t *testing.T, pg *pgdb.DB, host string) int {
	t.Helper()
	var n int
	if err := pg.QueryRow(`SELECT count(*) FROM assets WHERE domain=$1 OR url LIKE $2`, host, "%"+host+"%").Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// ---- 入口 1：POST /api/assets（server/assets.go insertAssets）----

func TestF18InsertAssetsAPIFailsClosedWhenRuleLoadFails(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { m.Close() })
	pg := m.pg
	s := &Server{m: m}
	stamp := time.Now().UnixNano()
	blockedHost := fmt.Sprintf("f18gate-blocked-%d.example.com", stamp)
	okHost := fmt.Sprintf("f18gate-ok-%d.example.com", stamp)
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM assets WHERE domain LIKE $1`, "%f18gate-%-"+fmt.Sprint(stamp)+"%") })

	f := newF18GateRuleFailure(t)
	f18SwapDB(t, m, f)
	f.hold("asset_intercept_rules", "task_intercept_rules")

	code, body := postAssets(t, s, map[string]any{
		"assets": []any{map[string]any{"type": "root_domain", "domain": blockedHost}},
	})
	if code != http.StatusInternalServerError {
		t.Fatalf("规则加载失败时 POST /api/assets 应返回 500（fail-closed），得到 %d body=%v", code, body)
	}
	msg, _ := body["error"].(string)
	f18AssertGateLoadRefusal(t, msg)
	if n := f18AssetRows(t, pg, blockedHost); n != 0 {
		t.Fatalf("闸门加载规则失败时资产仍落库 (%d 行)", n)
	}

	// 对照：同一个句柄，解锁后读写都正常 —— 证明上面的 0 行是闸门拦下的，
	// 而不是「整个数据库都不可用」。
	f.release()
	code, body = postAssets(t, s, map[string]any{
		"assets": []any{map[string]any{"type": "root_domain", "domain": okHost}},
	})
	if code != http.StatusOK {
		t.Fatalf("解锁后正常资产应通过，得到 %d body=%v", code, body)
	}
	if n := f18AssetRows(t, pg, okHost); n != 1 {
		t.Fatalf("解锁后正常资产未落库 (%d 行)", n)
	}
}

// ---- 入口 2：POST /api/tasks 建任务（server/server.go createTask）----

func TestF18CreateTaskFailsClosedWhenRuleLoadFails(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { m.Close() })
	pg := m.pg
	ctxS, cancelS := context.WithCancel(context.Background())
	td := t.TempDir()
	s := New(ctxS, m, td, td, td)
	quiesceServerOnCleanup(t, s, cancelS)

	stamp := time.Now().UnixNano()
	marker := fmt.Sprintf("f18gate-%d", stamp)
	host := fmt.Sprintf("www.%s.example.com", marker)
	t.Cleanup(func() {
		_, _ = pg.Exec(`DELETE FROM assets WHERE domain LIKE $1`, "%"+marker+"%")
		_, _ = pg.Exec(`DELETE FROM tasks WHERE description LIKE $1`, "%"+marker+"%")
	})

	create := func() (int, string) {
		t.Helper()
		raw, err := json.Marshal(map[string]any{
			"description": "评估 https://" + host + "/ 的安全性 " + marker,
			"goal":        "完成评估",
		})
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		s.createTask(rec, httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(string(raw))))
		return rec.Code, rec.Body.String()
	}

	f := newF18GateRuleFailure(t)
	f18SwapDB(t, m, f)
	f.hold("asset_intercept_rules")

	// 描述里的 URL 会被 seed() 解析出 host 直接落库，所以建任务入口必须
	// 在规则读不到时拒绝建任务（否则 DB 抖动就等于内置黑名单静默失效）。
	code, rawBody := create()
	if code != http.StatusInternalServerError {
		t.Fatalf("规则加载失败时建任务应返回 500（fail-closed），得到 %d body=%s", code, rawBody)
	}
	f18AssertGateLoadRefusal(t, rawBody)
	var tasks int
	if err := pg.QueryRow(`SELECT count(*) FROM tasks WHERE description LIKE $1`, "%"+marker+"%").Scan(&tasks); err != nil {
		t.Fatal(err)
	}
	if tasks != 0 {
		t.Fatalf("闸门加载规则失败时仍创建了任务 (%d 行)", tasks)
	}
	if n := f18AssetRows(t, pg, host); n != 0 {
		t.Fatalf("闸门加载规则失败时种子资产仍落库 (%d 行)", n)
	}

	// 对照：解锁后同一个请求照常建任务（核心功能未被 fail-closed 误伤）。
	f.release()
	code, rawBody = create()
	if code != http.StatusCreated {
		t.Fatalf("解锁后正常目标应照常建任务，得到 %d body=%s", code, rawBody)
	}
	var out map[string]any
	if err := json.Unmarshal([]byte(rawBody), &out); err != nil {
		t.Fatal(err)
	}
	if id, _ := out["id"].(string); id != "" {
		t.Cleanup(func() {
			if task, ok := m.Task(id); ok {
				_, _ = m.DeleteTask(task.ID, DeleteTaskOptions{DeleteAssets: true})
			}
		})
	}
}

// ---- 入口 3：server/server.go seed()（描述/目标里的 URL 直接落库）----

func TestF18SeedFailsClosedWhenRuleLoadFails(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { m.Close() })
	pg := m.pg
	stamp := time.Now().UnixNano()
	blockedHost := fmt.Sprintf("f18seed-blocked-%d.example.com", stamp)
	okHost := fmt.Sprintf("f18seed-ok-%d.example.com", stamp)
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM assets WHERE domain LIKE $1`, "%f18seed-%-"+fmt.Sprint(stamp)+"%") })

	task, err := m.CreateTaskWithOptions(fmt.Sprintf("f18 seed gate %d", stamp), "goal", pgdb.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{DeleteAssets: true}) })

	s := &Server{m: m}
	f := newF18GateRuleFailure(t)
	f18SwapDB(t, m, f)
	f.hold("asset_intercept_rules", "task_intercept_rules")

	s.seed(task, "https://"+blockedHost)
	if n := f18AssetRows(t, pg, blockedHost); n != 0 {
		t.Fatalf("闸门加载规则失败时 seed 仍写入种子资产 (%d 行)", n)
	}

	// 对照：解锁后 seed 照常落库。seed 一条 https 目标会经 UpsertHTTPService
	// 连带建出 root_domain 行，所以这里只断言「确实写进去了」而不是精确行数。
	f.release()
	s.seed(task, "https://"+okHost)
	if n := f18AssetRows(t, pg, okHost); n == 0 {
		t.Fatal("解锁后 seed 未写入种子资产（fail-closed 误伤了正常路径）")
	}
}

// ---- 入口 4：POST /api/sync/scopesentry/sync（server/sync_scopesentry.go）----
//
// 说明：ssIngest 自身不加载规则——规则由 syncSSRun 在循环外一次装载后作为参数
// 传入（见 ssIngest 注释）。该文件的 fail-closed 点因此是 syncSSRun，本测试打
// 的就是它，断言的仍然是「规则读不到 → 整批不落库」。
func TestF18SyncSSRunFailsClosedWhenRuleLoadFails(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { m.Close() })
	s := &Server{m: m}

	f := newF18GateRuleFailure(t)
	f18SwapDB(t, m, f)
	f.hold("asset_intercept_rules")

	body, err := json.Marshal(map[string]any{
		"dimension": "project",
		"targets":   []string{fmt.Sprintf("f18-nonexistent-%d", time.Now().UnixNano())},
	})
	if err != nil {
		t.Fatal(err)
	}
	rec := httptest.NewRecorder()
	s.syncSSRun(rec, httptest.NewRequest(http.MethodPost, "/api/sync/scopesentry/sync", strings.NewReader(string(body))))
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("规则加载失败时同步应整批中止返回 500，得到 %d body=%s", rec.Code, rec.Body.String())
	}
	f18AssertGateLoadRefusal(t, rec.Body.String())
	// 必须整批中止而不是「部分成功」：被拒时不能报告任何同步计数。
	if strings.Contains(rec.Body.String(), "synced") {
		t.Fatalf("同步被拒绝时不应报告任何同步计数: %s", rec.Body.String())
	}
}

// ---- 入口 5：body / 条目上限（server/assets.go perf #217/#218）----
//
// 这些上限此前零测试：超限必须是 413/400 且【一行都不落库】，正常值必须通过。
func TestF18AssetMutationCaps(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { m.Close() })
	s := &Server{m: m}
	pg := m.pg
	stamp := time.Now().UnixNano()
	t.Cleanup(func() { _, _ = pg.Exec(`DELETE FROM assets WHERE domain LIKE $1`, "%f18cap-"+fmt.Sprint(stamp)+"%") })

	t.Run("oversized body is 413", func(t *testing.T) {
		// 2MiB+1 的 domain 让整个正文超过 maxAssetMutationBodyBytes。
		long := "f18cap-" + strings.Repeat("x", maxAssetMutationBodyBytes) + ".example.com"
		body, err := json.Marshal(map[string]any{
			"assets": []any{map[string]any{"type": "root_domain", "domain": long}},
		})
		if err != nil {
			t.Fatal(err)
		}
		if len(body) <= maxAssetMutationBodyBytes {
			t.Fatalf("正文构造失败：%d 字节，未超过上限 %d", len(body), maxAssetMutationBodyBytes)
		}
		rec := httptest.NewRecorder()
		s.insertAssets(rec, httptest.NewRequest(http.MethodPost, "/api/assets", strings.NewReader(string(body))))
		if rec.Code != http.StatusRequestEntityTooLarge {
			t.Fatalf("超大正文应返回 413，得到 %d body=%.200s", rec.Code, rec.Body.String())
		}
		var n int
		if err := pg.QueryRow(`SELECT count(*) FROM assets WHERE domain LIKE $1`, "f18cap-%").Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("超大正文被拒后仍落库 (%d 行)", n)
		}
	})

	t.Run("too many assets is 400", func(t *testing.T) {
		assets := make([]any, 0, maxAssetInsertItems+1)
		for i := 0; i <= maxAssetInsertItems; i++ {
			assets = append(assets, map[string]any{
				"type":   "root_domain",
				"domain": fmt.Sprintf("f18cap-%d-%d.example.com", stamp, i),
			})
		}
		code, body := postAssets(t, s, map[string]any{"assets": assets})
		if code != http.StatusBadRequest {
			t.Fatalf("assets 超过 %d 条应返回 400，得到 %d body=%v", maxAssetInsertItems, code, body)
		}
		if msg, _ := body["error"].(string); !strings.Contains(msg, "上限") {
			t.Fatalf("400 应说明数量上限，得到 %v", body)
		}
		var n int
		if err := pg.QueryRow(`SELECT count(*) FROM assets WHERE domain LIKE $1`, "%f18cap-"+fmt.Sprint(stamp)+"%").Scan(&n); err != nil {
			t.Fatal(err)
		}
		if n != 0 {
			t.Fatalf("超量批次被拒后仍落库 (%d 行)", n)
		}
	})

	t.Run("too many delete ids is 400", func(t *testing.T) {
		ids := make([]int64, 0, maxAssetDeleteIDs+1)
		for i := 0; i <= maxAssetDeleteIDs; i++ {
			ids = append(ids, int64(i+1))
		}
		raw, err := json.Marshal(map[string]any{"ids": ids})
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		s.deleteAssets(rec, httptest.NewRequest(http.MethodDelete, "/api/assets", strings.NewReader(string(raw))))
		if rec.Code != http.StatusBadRequest {
			t.Fatalf("ids 超过 %d 条应返回 400，得到 %d body=%s", maxAssetDeleteIDs, rec.Code, rec.Body.String())
		}
		if !strings.Contains(rec.Body.String(), "上限") {
			t.Fatalf("400 应说明数量上限，得到 %s", rec.Body.String())
		}
	})

	t.Run("normal values pass", func(t *testing.T) {
		host := fmt.Sprintf("f18cap-normal-%d.example.com", stamp)
		code, body := postAssets(t, s, map[string]any{
			"assets": []any{map[string]any{"type": "root_domain", "domain": host}},
		})
		if code != http.StatusOK {
			t.Fatalf("正常单条插入应通过，得到 %d body=%v", code, body)
		}
		results, _ := body["results"].([]any)
		if len(results) != 1 {
			t.Fatalf("正常插入应写入 1 条，得到 results=%v errors=%v", body["results"], body["errors"])
		}
		var id int64
		if err := pg.QueryRow(`SELECT id FROM assets WHERE domain=$1`, host).Scan(&id); err != nil {
			t.Fatal(err)
		}
		raw, err := json.Marshal(map[string]any{"ids": []int64{id}})
		if err != nil {
			t.Fatal(err)
		}
		rec := httptest.NewRecorder()
		s.deleteAssets(rec, httptest.NewRequest(http.MethodDelete, "/api/assets", strings.NewReader(string(raw))))
		if rec.Code != http.StatusOK {
			t.Fatalf("正常单条删除应通过，得到 %d body=%s", rec.Code, rec.Body.String())
		}
		if n := f18AssetRows(t, pg, host); n != 0 {
			t.Fatalf("正常删除后仍有 %d 行", n)
		}
	})
}
