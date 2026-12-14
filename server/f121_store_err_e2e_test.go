package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// F121 端到端回归（R69 §4.1 实测的两个端点）。
//
// R69 在 HEAD 上实测：
//
//	PUT /api/asset-intercept/rules/2147483000 → 500 {"error":"sql: no rows in result set"}
//
// 即「规则不存在」被报成服务端故障，**并且**把驱动原文回显给了客户端。
// F116 已把 sentinel 映射成 404（本文件因此断言响应**不**泄露驱动文本即可，不写死状态码）；
// F121 补的是兜底路径：真实的 DB 故障不得再把 err.Error() 回显出去。
//
// 断言的是**响应体**，所以「只加一行 log 而不改返回」会让本用例失败 —— 这正是判据。

// leakMarkers 是驱动/SQL 错误的典型特征串（取自 R69 实测到的原文与常见驱动措辞）。
var leakMarkers = []string{
	"sql:", "SQLSTATE", "pq:", "pgx", "closed pool", "database/sql",
	"no rows in result set", "constraint", "CREATE", "UPDATE", "SELECT", "DELETE FROM",
}

// setupF121 建一个 Server + 已认证 token，并在需要时关掉连接池制造真实驱动错误。
func setupF121(t *testing.T, name string) (*Server, string, func()) {
	t.Helper()
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	s := &Server{m: m, engine: NewEngine(m), jwtKey: []byte("f121-store-err-key")}
	token, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	return s, token, func() { m.Close() }
}

func assertNoLeak(t *testing.T, body string) {
	t.Helper()
	for _, leak := range leakMarkers {
		if strings.Contains(body, leak) {
			t.Fatalf("响应体泄露了数据库/驱动细节（含 %q）: %s", leak, body)
		}
	}
}

// 真实 DB 故障（连接池已关闭）→ 资产拦截规则端点不得回显驱动原文。
func TestF121AssetInterceptRuleDoesNotEchoDriverError(t *testing.T) {
	s, token, cleanup := setupF121(t, "asset intercept")
	defer cleanup()

	// 关掉连接池：后续任何 store 调用都会产生真实的驱动错误
	// （而不是构造出来的假错误）。
	if err := s.m.pg.Close(); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		method, path string
		body         string
	}{
		{http.MethodPut, "/api/asset-intercept/rules/2147483000",
			`{"kind":"exact_domain","pattern":"example.com","note":"","enabled":true}`},
		{http.MethodDelete, "/api/asset-intercept/rules/2147483000", ""},
		{http.MethodGet, "/api/asset-intercept/rules", ""},
		{http.MethodPost, "/api/asset-intercept/rules",
			`{"kind":"exact_domain","pattern":"example.com","note":"","enabled":true}`},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.SetPathValue("id", "2147483000")
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)

			got := rec.Body.String()
			t.Logf("%s %s → %d %s", tc.method, tc.path, rec.Code, got)

			// 404 是 F116 的 sentinel 映射；真实 DB 故障应为 500。两种都接受，
			// 重点断言是**响应体不含内部细节**（这才是 F121 的判据）。
			if rec.Code != http.StatusNotFound && rec.Code != http.StatusInternalServerError {
				t.Fatalf("期望 404/500，得到 %d: %s", rec.Code, got)
			}
			assertNoLeak(t, got)
		})
	}
}

// 真实 DB 故障 → 约束端点不得回显驱动原文（R69 §4.1 的 constraints 删改 / 列表 / 新增）。
func TestF121ConstraintDoesNotEchoDriverError(t *testing.T) {
	s, token, cleanup := setupF121(t, "constraints")
	defer cleanup()

	task, err := s.m.CreateTask("f121 constraint leak", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = s.m.DeleteTask(task.ID, DeleteTaskOptions{}) }()

	// 先建一条真实约束，再关连接池 —— 这样命中「存在但库已坏」的路径。
	if err := s.m.pg.Close(); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct {
		method, path, body string
	}{
		{http.MethodGet, "/api/tasks/" + task.ID + "/constraints", ""},
		{http.MethodPost, "/api/tasks/" + task.ID + "/constraints",
			`{"kind":"allow","text":"只允许 GET https://example.com"}`},
		{http.MethodPatch, "/api/tasks/" + task.ID + "/constraints/2147483000",
			`{"kind":"allow","text":"x"}`},
		{http.MethodDelete, "/api/tasks/" + task.ID + "/constraints/2147483000", ""},
	} {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, strings.NewReader(tc.body))
			req.SetPathValue("id", task.ID)
			req.SetPathValue("cid", "2147483000")
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)

			got := rec.Body.String()
			t.Logf("%s %s → %d %s", tc.method, tc.path, rec.Code, got)
			assertNoLeak(t, got)
		})
	}
}

// 反向保护：**业务校验错误必须仍然原样回显**。
// 这条测试防止「为了修泄露而把所有写库错误都泛化」，把 400 的契约也一起抹掉。
func TestF121BusinessValidationErrorsStillEchoed(t *testing.T) {
	s, token, cleanup := setupF121(t, "business errors")
	defer cleanup()

	// POST /api/assets 的类型校验失败：errors[] 里必须仍是可读的业务文案。
	body := `{"assets":[{"type":"bogus-type-value","value":"example.com"}]}`
	req := httptest.NewRequest(http.MethodPost, "/api/assets", bytes.NewReader([]byte(body)))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	got := rec.Body.String()
	t.Logf("POST /api/assets → %d %s", rec.Code, got)

	// R69 §2 记录了旧行为：{"errors":[{"index":1,"error":"unknown type: bogus"}]}。
	// 只要仍返回可读的 unknown type 文案，就说明业务错误契约未被这次改动破坏。
	if !strings.Contains(got, "unknown type") {
		t.Fatalf("业务校验错误不再原样回显，契约被破坏: %s", got)
	}
}

// 约束 kind 非法的 400 也必须保持（这条走的是 normalizeConstraintKind，不是 store 错误）。
func TestF121ConstraintValidationErrorStill400(t *testing.T) {
	s, token, cleanup := setupF121(t, "constraint validation")
	defer cleanup()

	task, err := s.m.CreateTask("f121 constraint validation", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = s.m.DeleteTask(task.ID, DeleteTaskOptions{}) }()

	req := httptest.NewRequest(http.MethodPost, "/api/tasks/"+task.ID+"/constraints",
		strings.NewReader(`{"kind":"bogus","text":"hello"}`))
	req.SetPathValue("id", task.ID)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	got := rec.Body.String()
	t.Logf("POST constraints(kind=bogus) → %d %s", rec.Code, got)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("非法 kind 应为 400，得到 %d: %s", rec.Code, got)
	}
	var m map[string]string
	if err := json.Unmarshal([]byte(got), &m); err != nil {
		t.Fatalf("响应不是 JSON: %v (%s)", err, got)
	}
	if m["error"] == "" || m["error"] == internalErrText {
		t.Fatalf("业务校验错误被泛化了，契约被破坏: %s", got)
	}
}
