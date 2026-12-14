package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
	"github.com/Autumn-27/artex/intercept"
)

// F95 regression (OCR Medium `db/intercept.go:104` / `server/intercept.go:193`):
// 切换一个不存在的拦截规则必须报错，不能回 200 {"ok":true,"enabled":…}。
//
// 修复前 ToggleInterceptRule 忽略 RowsAffected，DELETE 掉的行也照样报成功：
// 前端据此显示「已启用/已禁用」，而库里什么都没有——下次刷新状态又变回去，
// 中间没有任何地方能解释这次翻转。修复后 db 层回 sql.ErrNoRows、handler 映成 404。
//
// 需要 PG（TestMain 无 DSN 时本用例 t.Skip，属正常环境跳过）。
func TestF95InterceptToggleMissingRuleIsNotFound(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		f169DBUnavailable(t, err)
	}
	d, err := db.Open(dsn)
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { _ = d.Close() })

	m := &Manager{pg: d, interceptor: intercept.New(d)}
	s := &Server{m: m, jwtKey: []byte("f95-toggle-missing-rule-key")}
	h := s.Handler()
	token, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}

	do := func(path, body string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, path, strings.NewReader(body))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	// An id that cannot exist: the sequence starts at 1.
	const missingID = 9223372036854775806
	rec := do("/api/intercept/rules/9223372036854775806/toggle", `{"enabled":true}`)
	if rec.Code != http.StatusNotFound {
		t.Fatalf("toggling a nonexistent rule: status = %d, body = %s (want 404; 200 means the UI "+
			"reports a state that was never persisted)", rec.Code, rec.Body.String())
	}

	// The real path must still work: create → toggle → observe the stored value.
	rule, err := m.pg.CreateInterceptRule("f95-toggle", "tool_name", "string", "Bash", "deny", "", 0, true, true, 60, "deny")
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = m.pg.Exec(`DELETE FROM intercept_rules WHERE id=$1`, rule.ID) })

	rec = do("/api/intercept/rules/"+i64s(rule.ID)+"/toggle", `{"enabled":false}`)
	if rec.Code != http.StatusOK {
		t.Fatalf("toggle existing rule: status = %d, body = %s", rec.Code, rec.Body.String())
	}
	var payload struct {
		OK      bool `json:"ok"`
		Enabled bool `json:"enabled"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &payload); err != nil {
		t.Fatalf("decode toggle response: %v (%s)", err, rec.Body.String())
	}
	if !payload.OK || payload.Enabled {
		t.Fatalf("toggle response = %+v, want ok=true enabled=false", payload)
	}
	// The reported state must match what is actually stored — the whole point of
	// the fix is that the answer is now derived from a write that really happened.
	var stored bool
	if err := d.QueryRow(`SELECT enabled FROM intercept_rules WHERE id=$1`, rule.ID).Scan(&stored); err != nil {
		t.Fatal(err)
	}
	if stored {
		t.Fatalf("rule %d still enabled in DB after toggle reported enabled=false", rule.ID)
	}
}

// F95 regression: 非法 timeout_action 在写入接口上必须被拒（400），
// 而不是落库后在运行期被静默当成 deny。
func TestF95InterceptCreateRuleRejectsBadTimeoutAction(t *testing.T) {
	dsn, _, err := db.DSN()
	if err != nil {
		f169DBUnavailable(t, err)
	}
	d, err := db.Open(dsn)
	if err != nil {
		f169DBUnavailable(t, err)
	}
	t.Cleanup(func() { _ = d.Close() })

	m := &Manager{pg: d, interceptor: intercept.New(d)}
	s := &Server{m: m, jwtKey: []byte("f95-bad-timeout-action-key")}
	h := s.Handler()
	token, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	// Registered before the request: a rejected POST must persist nothing, but this
	// also sweeps any row an earlier run left behind, so the "no row" assertion
	// below cannot be fooled (or poisoned) by leftover state.
	t.Cleanup(func() { _, _ = d.Exec(`DELETE FROM intercept_rules WHERE name='f95-bad-timeout'`) })
	_, _ = d.Exec(`DELETE FROM intercept_rules WHERE name='f95-bad-timeout'`)

	body := `{"name":"f95-bad-timeout","enabled":true,"priority":0,` +
		`"match_target":"tool_name","match_type":"string","pattern":"Bash",` +
		`"action":"ask","message":"","timeout_enabled":true,"timeout_seconds":60,` +
		`"timeout_action":"ALLOW"}`

	req := httptest.NewRequest(http.MethodPost, "/api/intercept/rules", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)

	if rec.Code != http.StatusBadRequest {
		t.Fatalf("timeout_action=\"ALLOW\": status = %d, body = %s (want 400 — otherwise it is "+
			"stored as-is and every timeout silently blocks)", rec.Code, rec.Body.String())
	}
	// Nothing may be persisted for a rejected request.
	var n int
	if err := d.QueryRow(`SELECT count(*) FROM intercept_rules WHERE name='f95-bad-timeout'`).Scan(&n); err != nil {
		t.Fatal(err)
	}
	if n != 0 {
		t.Fatalf("rejected rule was persisted anyway (%d rows)", n)
	}
}
