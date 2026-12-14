package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// R86: 同一类「幻影成功」的两个未修点。
//
// F124 在 triggers.go 修掉了「UPDATE/DELETE ... WHERE id=$1 影响 0 行却回 200 ok」。
// 但 server_mgmt.go 里 DELETE /api/mcp/{id} 与 DELETE /api/llm/profiles/{id} 用
// `id, _ := pathInt(r, "id")` 丢掉了解析结果：路径参数不是数字时 id=0，SQL 影响 0 行，
// 接口照样回 200 —— 与「删除成功」无法区分。
//
// 本测试是**红→绿**的证据：修复前 200，修复后 400。
func TestR86DeleteWithNonNumericIDIsNotPhantomSuccess(t *testing.T) {
	s, token, cleanup := setupF121(t, "r86 phantom delete")
	defer cleanup()
	h := s.Handler()

	cases := []struct {
		method string
		path   string
		// wantStatus 是本次修复后要求的状态码；0 表示只要求「不是 2xx」。
		wantStatus int
		note       string
	}{
		{http.MethodDelete, "/api/mcp/not-a-number", http.StatusBadRequest,
			"pathInt 丢掉了 ok，id=0 时 DELETE 影响 0 行却回 200 {\"deleted\":0}"},
		{http.MethodDelete, "/api/llm/profiles/not-a-number", 0,
			"顺带记录：这里已是 404（不是幻影成功）。400 与 404 的取舍属契约判断，本组不改。"},
	}

	for _, tc := range cases {
		t.Run(tc.method+" "+tc.path, func(t *testing.T) {
			req := httptest.NewRequest(tc.method, tc.path, nil)
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			h.ServeHTTP(rec, req)

			body := strings.TrimSpace(rec.Body.String())
			t.Logf("%s %s -> %d %s", tc.method, tc.path, rec.Code, body)

			if rec.Code >= 200 && rec.Code < 300 {
				t.Errorf("路径参数不是数字时被当成 id=0 并报成功：返回 %d %s —— 非法的 id 不能报成功（%s）",
					rec.Code, body, tc.note)
				return
			}
			if tc.wantStatus != 0 && rec.Code != tc.wantStatus {
				t.Errorf("路径 id 非法应回 %d，得到 %d %s", tc.wantStatus, rec.Code, body)
			}
			var m map[string]any
			if err := json.Unmarshal([]byte(body), &m); err != nil {
				t.Errorf("错误响应应为 JSON: %v (%q)", err, body)
			}
		})
	}
}

// 合法 id 的行为必须逐字保持（契约不回退）。
func TestR86DeleteWithNumericIDKeepsContract(t *testing.T) {
	s, token, cleanup := setupF121(t, "r86 numeric delete")
	defer cleanup()
	h := s.Handler()

	// 不存在的大 id：仍然 200 {"deleted":<id>}（DELETE 幂等，这是既有契约）。
	req := httptest.NewRequest(http.MethodDelete, "/api/mcp/999999999", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("数字 id 的既有契约被破坏: %d %s", rec.Code, rec.Body.String())
	}
	var m map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &m); err != nil {
		t.Fatalf("响应不是 JSON: %v", err)
	}
	if got, _ := m["deleted"].(float64); got != 999999999 {
		t.Fatalf("回显的 id 不对: %v", m["deleted"])
	}
	t.Logf("DELETE /api/mcp/999999999 -> %d %s", rec.Code, rec.Body.String())
}
