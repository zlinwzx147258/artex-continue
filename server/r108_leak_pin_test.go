package server

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	pgdb "github.com/Autumn-27/artex/db"
)

// =====================================================================
// R108 · 新确证的两处错误回显泄露（F121/F129 漏网）
//
// 用「关闭连接池」制造真实驱动错误（与 f121/f129/f133 同一手法），断言响应体里
// 不得出现驱动/SQL 特征串。这些用例在修复前必须 FAIL（红），修复后 PASS（绿）。
//
// 两个站点：
//  1. server/task_archives.go:753 writeArchiveError 的兜底分支 ——
//     `writeErr(w, status, err.Error())`，err 是 pgdb 的驱动错误原文。
//  2. server/sync_scopesentry.go:193/236/334 —— `writeErr(w, 502, err.Error())`，
//     err 来自 scopeSentryClient → findMCPByName → s.m.pg.ListMCP()（DB 故障时
//     就是驱动原文）。
// =====================================================================

func r108AssertNoDriverLeak(t *testing.T, where string, code int, body string) {
	t.Helper()
	t.Logf("%s -> %d %s", where, code, truncateForLog(body, 160))
	for _, m := range leakMarkers {
		if strings.Contains(body, m) {
			t.Errorf("R108 泄露：%s 的响应体含驱动/SQL 特征串 %q\n    正文: %s", where, m, body)
		}
	}
	for _, extra := range []string{"database is closed", "pgx", "closed pool"} {
		if strings.Contains(strings.ToLower(body), strings.ToLower(extra)) {
			t.Errorf("R108 泄露：%s 的响应体含 %q\n    正文: %s", where, extra, body)
		}
	}
	if strings.TrimSpace(body) == "" {
		t.Errorf("R108：%s 的响应体为空，客户端拿不到任何可读原因", where)
	}
}

// ① 单个归档/恢复/删除端点。
func TestR108TaskArchiveDoesNotEchoDriverError(t *testing.T) {
	s, token, cleanup := setupF121(t, "r108 archive leak")
	defer cleanup()
	h := s.Handler()

	if err := s.m.pg.Close(); err != nil {
		t.Fatalf("关闭连接池: %v", err)
	}

	for _, tc := range []struct{ name, method, path string }{
		{"archive", http.MethodPost, "/api/tasks/2147483000/archive"},
		{"restore", http.MethodPost, "/api/task-archives/2147483000/restore"},
		{"delete", http.MethodDelete, "/api/task-archives/2147483000"},
	} {
		req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(`{}`))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		// 前提自检：必须真的走到了 store 错误分支。
		if rec.Code != http.StatusInternalServerError && rec.Code != http.StatusConflict {
			t.Logf("%s 未走到 store 错误分支（code=%d）——本例对该端点不适用", tc.name, rec.Code)
			continue
		}
		r108AssertNoDriverLeak(t, "POST/DELETE "+tc.path, rec.Code, rec.Body.String())
	}
}

// ② 批量归档：per-item 的 Error 字段此前是 err.Error() 原文，也会回显给客户端。
func TestR108TaskArchiveBatchDoesNotEchoDriverError(t *testing.T) {
	s, token, cleanup := setupF121(t, "r108 archive batch leak")
	defer cleanup()
	h := s.Handler()

	if err := s.m.pg.Close(); err != nil {
		t.Fatalf("关闭连接池: %v", err)
	}

	for _, tc := range []struct{ name, path, body string }{
		{"archive batch", "/api/tasks/archive/batch", `{"task_ids":["2147483000"]}`},
		{"restore batch", "/api/task-archives/restore/batch", `{"archive_ids":[2147483000]}`},
		{"delete batch", "/api/task-archives/delete/batch", `{"archive_ids":[2147483000]}`},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader(tc.body))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusAccepted && rec.Code != http.StatusOK {
			t.Logf("%s 未返回批结果（code=%d %s）——跳过", tc.name, rec.Code,
				truncateForLog(rec.Body.String(), 100))
			continue
		}
		r108AssertNoDriverLeak(t, "POST "+tc.path, rec.Code, rec.Body.String())
	}
}

// ③ 同步端点：DB 故障时 scopeSentryClient 的错误就是驱动原文。
func TestR108SyncScopeSentryDoesNotEchoDriverError(t *testing.T) {
	s, token, cleanup := setupF121(t, "r108 sync leak")
	defer cleanup()
	h := s.Handler()

	if err := s.m.pg.Close(); err != nil {
		t.Fatalf("关闭连接池: %v", err)
	}

	for _, path := range []string{
		"/api/sync/scopesentry/projects",
		"/api/sync/scopesentry/tasks",
	} {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)

		if rec.Code != http.StatusBadGateway {
			t.Logf("%s 未走到 502 分支（code=%d）——跳过", path, rec.Code)
			continue
		}
		body := rec.Body.String()
		r108AssertNoDriverLeak(t, "GET "+path, rec.Code, body)
		// 修复后必须是「面向用户、无内部细节」的文案，且保留 502 语义。
		if !strings.Contains(body, "数据源") && !strings.Contains(body, "ScopeSentry") {
			t.Errorf("R108：%s 的文案没有指出是数据源/ScopeSentry 问题: %s", path, body)
		}
	}
}

// ④ 反方向：本次泛化不得吃掉「刻意面向用户」的文案。
//
// writeArchiveError 的六个 sentinel 与 sync 的「数据源不存在 / 未配置 URL」都是
// 用户需要看到的配置/业务原因；泛化只应作用于**未知**错误。
func TestR108GeneralisationKeepsBusinessWording(t *testing.T) {
	// ① 归档 sentinel → 必须原样保留（且状态码语义不变）。
	for _, tc := range []struct {
		name string
		err  error
		want int
	}{
		{"not found", pgdb.ErrTaskArchiveNotFound, http.StatusNotFound},
		{"ineligible", pgdb.ErrTaskArchiveIneligible, http.StatusConflict},
		{"queued", pgdb.ErrTaskArchiveQueued, http.StatusConflict},
		{"dependent", pgdb.ErrTaskArchiveDependent, http.StatusConflict},
		{"state", pgdb.ErrTaskArchiveState, http.StatusConflict},
		{"delete blocked", pgdb.ErrTaskArchiveDeleteBlocked, http.StatusConflict},
	} {
		w := httptest.NewRecorder()
		writeArchiveError(w, tc.err)
		got := decodeErr(t, w.Body.Bytes())
		t.Logf("writeArchiveError(%-14s) -> %d %q", tc.name, w.Code, got)
		if got != tc.err.Error() {
			t.Errorf("R108 把业务文案泛化掉了：%s 得到 %q，期望 %q", tc.name, got, tc.err.Error())
		}
		if w.Code != tc.want {
			t.Errorf("R108 状态码变化：%s 得到 %d，期望 %d", tc.name, w.Code, tc.want)
		}
	}

	// ② 包装后仍要命中 sentinel（errors.Is，不是字符串比较）。
	//
	// 期望值是**包装后**的 err.Error()（前缀由开发者自己写，与 writeStoreErr 的契约
	// 一致）；关键是它不能被泛化成 internalErrText —— 那会把一个可诊断的业务原因
	// 变成无信息量的兜底文案。
	w := httptest.NewRecorder()
	wrapped := fmt.Errorf("queue archive: %w", pgdb.ErrTaskArchiveNotFound)
	writeArchiveError(w, wrapped)
	if got := decodeErr(t, w.Body.Bytes()); got != wrapped.Error() {
		t.Errorf("R108 包装后的 sentinel 文案变了: %q，期望 %q", got, wrapped.Error())
	} else if got == internalErrText {
		t.Errorf("R108 包装后的业务原因被泛化: %q", got)
	}

	// ③ 未知错误 → 泛化，且不得出现驱动特征串。
	w = httptest.NewRecorder()
	writeArchiveError(w, errors.New("sql: database is closed (SQLSTATE 57P01)"))
	got := decodeErr(t, w.Body.Bytes())
	t.Logf("writeArchiveError(unknown) -> %d %q", w.Code, got)
	if got != internalErrText {
		t.Errorf("R108 未知错误未泛化: %q", got)
	}

	// ④ sync：数据源配置类提示必须原样保留（这是用户唯一的修复线索）。
	for _, msg := range []string{
		"数据源 ScopeSentry 不存在，请先创建",
		"数据源 ScopeSentry 未配置 URL，请先配置",
	} {
		got := scopeSentryErrText(errors.New(msg))
		t.Logf("scopeSentryErrText(%q) -> %q", msg, got)
		if got != msg {
			t.Errorf("R108 配置类提示被泛化掉了: 得到 %q，期望 %q", got, msg)
		}
	}
	// ⑤ sync：驱动错误必须泛化。
	if got := scopeSentryErrText(errors.New("sql: database is closed")); got == "sql: database is closed" {
		t.Errorf("R108 sync 驱动错误未泛化: %q", got)
	} else {
		t.Logf("scopeSentryErrText(driver) -> %q", got)
	}
}
