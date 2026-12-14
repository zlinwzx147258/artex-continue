package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// =====================================================================
// R78 · 新发现：POST /api/sync/scopesentry/sync 仍在 500 响应里回显 store 错误原文
//
// server/sync_scopesentry.go:323（资产闸门装载失败分支）：
//
//	writeErr(w, 500, "[资产闸门] 加载资产拦截规则失败，为安全起见本次未同步任何资产: "+err.Error())
//
// 这是 F121/F129 那轮「190+ 处 SQL 原始错误回显」清扫【漏掉的一处】：
//   - 该 err 直接来自 db.AssetStore.AssetGateRules() → ListAssetInterceptRules() →
//     pgx 驱动的查询错误，与 F121 修的其他端点同类；
//   - 该端点（server.go:890）不在任何 writeStoreErr 路径上，也不在白名单分流里；
//   - 危害与 F121 的文档完全一致：SQLSTATE / 表名 / 列名 / 驱动措辞直接回显给已认证用户。
//
// 本用例用「关掉连接池」制造真实驱动错误（与 f121/f129/f133 同一手法），
// 然后断言响应体里不得出现驱动特征串。**预期这个用例 FAIL** —— 它就是那条遗漏。
// =====================================================================

func TestR78SyncScopeSentryGateLoadDoesNotEchoDriverError(t *testing.T) {
	s, token, cleanup := setupF121(t, "r78 sync gate leak")
	defer cleanup()

	// 制造真实驱动错误：关掉连接池。
	if err := s.m.pg.Close(); err != nil {
		t.Fatalf("关闭连接池: %v", err)
	}

	body := `{"dimension":"project","targets":["1"],"asset_types":["subdomain"]}`
	req := httptest.NewRequest(http.MethodPost, "/api/sync/scopesentry/sync", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	got := rec.Body.String()
	t.Logf("响应 %d: %s", rec.Code, got)

	// 前提自检：这条路径必须真的走到了闸门装载失败（否则本例什么也没测）。
	if rec.Code != http.StatusInternalServerError {
		t.Skipf("未走到闸门 500 分支（code=%d），本例不适用", rec.Code)
	}
	if !strings.Contains(got, "资产闸门") {
		t.Skipf("响应不是闸门装载失败文案，本例不适用: %s", got)
	}

	for _, leak := range leakMarkers {
		if strings.Contains(got, leak) {
			t.Errorf("❌ 泄露：响应体含驱动/SQL 特征串 %q\n    完整响应: %s\n"+
				"    该分支（sync_scopesentry.go:323）是 F121/F129 清扫漏掉的一处，"+
				"与 f121_store_err_e2e_test.go 的同族用例口径不一致", leak, got)
		}
	}
	// 单独确认常见驱动措辞（leakMarkers 已含 sql:/SQLSTATE，这里补数据库关闭的措辞）
	for _, extra := range []string{"database is closed", "conn", "pgx", "closed pool"} {
		if strings.Contains(strings.ToLower(got), strings.ToLower(extra)) {
			t.Errorf("❌ 泄露：响应体含 %q（驱动内部状态）: %s", extra, got)
		}
	}
}

// TestR78WriteStoreErrStillHidesDriverError 是对照组：同一类错误走 writeStoreErr 时
// 必须被泛化。两组结论的差异正是「哪条路径漏了」的证据。
func TestR78WriteStoreErrStillHidesDriverError(t *testing.T) {
	w := httptest.NewRecorder()
	// 模拟一条 pgx 驱动错误（与关池后的真实措辞同形）。
	writeStoreErr(w, errDriverClosed())
	got := w.Body.String()
	t.Logf("writeStoreErr 响应: %s", got)
	for _, leak := range leakMarkers {
		if strings.Contains(got, leak) {
			t.Errorf("writeStoreErr 泄露了 %q: %s", leak, got)
		}
	}
}

func errDriverClosed() error {
	return &driverErr{"sql: database is closed"}
}

type driverErr struct{ s string }

func (e *driverErr) Error() string { return e.s }
