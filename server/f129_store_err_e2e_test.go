package server

import (
	"context"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// F129：F121 的分级判据漏掉的一批 DB 错误回显点。
//
// F121 修了 134 处、把余下 122 处归为「D 桶：不是 DB 错误来源」。那个分级只看了
// 调用名/文件名（json/io/事务/日志），于是**同一 `if err != nil` 块里已经用
// `errors.Is(err, db.ErrXxx)` 判过 sentinel** 的那些点被判成非 DB —— 而能命中
// db.Err sentinel 的 err 只可能来自 store/DB，这与调用名无关。
//
// 本文件锁定修复后的行为不变量：
//  1. 这些端点遇到**真实驱动错误**时，响应体不得含 sql:/SQLSTATE/表名/列名；
//  2. 业务 sentinel 与非 DB 端点的既有措辞必须逐字保持（契约）。
//
// 制造真实驱动错误的手段与 f121_store_err_e2e_test.go 一致：关掉连接池，
// 让后续 store 调用自己产生 driver error（不是构造出来的假错误）。
// leakMarkers / setupF121 / assertNoLeak 复用该文件（同 package）。

// f129Cases 是被 F129 补修、且能在「池已关闭」这一条件下真实到达的端点。
// 每个用例给出构造 err 所需的最小前置条件。
type f129Case struct {
	name   string
	method string
	path   string
	body   string
	// pathValue 需要显式注入的路径参数（httptest 不走 ServeMux）。
	pathValues map[string]string
	// wantStatus 允许的状态码；0 表示接受任意 4xx/5xx（只断言不泄露）。
	wantStatus []int
}

// POST /api/companies/reattribute —— coordinator 抽查项 #2。
// cs.RecomputeAttribution() 走 tx.Begin + Exec，池关闭后必然返回 driver error。
func TestF129ReattributeDoesNotEchoDriverError(t *testing.T) {
	s, token, cleanup := setupF121(t, "reattribute")
	defer cleanup()

	if err := s.m.pg.Close(); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodPost, "/api/companies/reattribute", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	got := rec.Body.String()
	t.Logf("POST /api/companies/reattribute → %d %s", rec.Code, got)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("池关闭后应 500，得到 %d: %s", rec.Code, got)
	}
	assertNoLeak(t, got)
}

// DELETE /api/companies/{id} —— coordinator 抽查项 #1。
// 同一 if 块里先 errors.Is(err, db.ErrCompanyNotFound)，说明 err 来自 store。
func TestF129DeleteCompanyDoesNotEchoDriverError(t *testing.T) {
	s, token, cleanup := setupF121(t, "delete company")
	defer cleanup()

	if err := s.m.pg.Close(); err != nil {
		t.Fatal(err)
	}

	for _, id := range []string{"2147483000", "1"} {
		req := httptest.NewRequest(http.MethodDelete, "/api/companies/"+id, nil)
		req.SetPathValue("id", id)
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)

		got := rec.Body.String()
		t.Logf("DELETE /api/companies/%s → %d %s", id, rec.Code, got)
		assertNoLeak(t, got)
	}
}

// GET /api/chat/mentions —— coordinator 抽查项 #3。
// 同一 if 块里先 errors.Is(err, db.ErrInvalidChatMentionCursor)。
func TestF129ChatMentionsDoesNotEchoDriverError(t *testing.T) {
	s, token, cleanup := setupF121(t, "chat mentions")
	defer cleanup()

	if err := s.m.pg.Close(); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodGet, "/api/chat/mentions?kind=asset&q=abc", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	got := rec.Body.String()
	t.Logf("GET /api/chat/mentions → %d %s", rec.Code, got)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("池关闭后应 500，得到 %d: %s", rec.Code, got)
	}
	assertNoLeak(t, got)
}

// DELETE /api/llm/records —— coordinator 抽查项 #4 (server/commands.go)。
// 该 handler 的 err 来自 s.m.PG().DeleteLLMRecords(task)。
func TestF129DeleteLLMRecordsDoesNotEchoDriverError(t *testing.T) {
	s, token, cleanup := setupF121(t, "llm records")
	defer cleanup()

	if err := s.m.pg.Close(); err != nil {
		t.Fatal(err)
	}

	req := httptest.NewRequest(http.MethodDelete, "/api/llm/records?task=1", nil)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)

	got := rec.Body.String()
	t.Logf("DELETE /api/llm/records → %d %s", rec.Code, got)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("池关闭后应 500，得到 %d: %s", rec.Code, got)
	}
	assertNoLeak(t, got)
}

// f129Setup 在 F121 的 setupF121 之上补齐两个 in-memory map。
//
// setupF121 构造的是裸 `&Server{...}`，没有 chatBusy/chatCancel。生产侧的
// NewServer(server.go:156) 一定会初始化它们，所以这不是线上缺陷；但
// pgDeleteConversationsBatch → reserveConversationTurnForDelete 会往
// `s.chatBusy[sessionID]` 写，nil map 会 panic，本文件的批量删除用例必须先补上。
// 只在本文件内补齐，不去改 F121 的 setupF121（那是 F121 的文件）。
func f129Setup(t *testing.T, name string) (*Server, string, func()) {
	t.Helper()
	s, token, cleanup := setupF121(t, name)
	if s.chatBusy == nil {
		s.chatBusy = map[string]bool{}
	}
	if s.chatCancel == nil {
		s.chatCancel = map[string]context.CancelCauseFunc{}
	}
	return s, token, cleanup
}

// F129 普查出的其余 DB 来源端点，逐一在「池已关闭」下断言不泄露。
// 这些都带路由参数，直接用 ServeMux 分发（SetPathValue 由 mux 完成）。
func TestF129OtherStoreBackedEndpointsDoNotEchoDriverError(t *testing.T) {
	s, token, cleanup := f129Setup(t, "other store endpoints")
	defer cleanup()

	// 先建一个真实任务，供 /api/tasks/{id}/... 类端点使用。
	task, err := s.m.CreateTask("f129 leak sweep", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = s.m.DeleteTask(task.ID, DeleteTaskOptions{}) }()

	if err := s.m.pg.Close(); err != nil {
		t.Fatal(err)
	}

	cases := []f129Case{
		// settings（8 个 SetBool/SetSetting 分支中的代表）
		{name: "settings", method: http.MethodPut, path: "/api/settings",
			body: `{"traffic_capture":true,"llm_record":true,"noa_compaction":true,"notify_enabled":true,"constraints_inject_planner":true,"python_interpreter":"/usr/bin/python3"}`},
		// agents CRUD
		{name: "list agents", method: http.MethodGet, path: "/api/agents"},
		{name: "update agent", method: http.MethodPatch, path: "/api/agents/planner",
			body: `{"name":"x","description":"y"}`},
		{name: "save agent config", method: http.MethodPut, path: "/api/agents/planner/config",
			body: `{"llm_profile_id":null,"max_turns":5,"run_seconds":60,"web_search":false,"interactive_shell":false}`},
		{name: "save wrapup", method: http.MethodPut, path: "/api/agents/planner/wrapup",
			body: `{"prompt":"p","max_turns":3}`},
		// triggers
		{name: "list triggers", method: http.MethodGet, path: "/api/agents/planner/triggers"},
		{name: "create trigger", method: http.MethodPost, path: "/api/agents/planner/triggers",
			body: `{"enabled":true,"interval_sec":60}`},
		{name: "update trigger", method: http.MethodPatch, path: "/api/triggers/2147483000",
			body: `{"enabled":true,"interval_sec":60}`},
		{name: "delete trigger", method: http.MethodDelete, path: "/api/triggers/2147483000"},
		// task sub-resources
		{name: "task llm resolution", method: http.MethodGet,
			path: "/api/tasks/{id}/llm/resolution", pathValues: map[string]string{"id": task.ID}},
		{name: "edit goal", method: http.MethodPatch,
			path: "/api/tasks/{id}/goals/2147483000",
			body: `{"text":"new goal text"}`, pathValues: map[string]string{"id": task.ID}},
		{name: "delete goal", method: http.MethodDelete,
			path: "/api/tasks/{id}/goals/2147483000", pathValues: map[string]string{"id": task.ID}},
		// exploration read paths
		{name: "intents", method: http.MethodGet, path: "/api/exploration/intents"},
		{name: "activity", method: http.MethodGet, path: "/api/exploration/activity"},
		{name: "activity history", method: http.MethodGet, path: "/api/exploration/activity/history"},
		{name: "activity detail", method: http.MethodGet, path: "/api/exploration/activity/1"},
		// conversations
		{name: "update conversation", method: http.MethodPatch, path: "/api/conversations/2147483000/profile",
			body: `{"llm_profile_id":null}`},
		{name: "delete conversation", method: http.MethodDelete, path: "/api/conversations/2147483000"},
		{name: "batch delete conversations", method: http.MethodPost, path: "/api/conversations/delete/batch",
			body: `{"ids":[2147483000]}`},
		// custom tools
		{name: "create custom tool", method: http.MethodPost, path: "/api/tools/custom",
			body: `{"key":"f129-tool","description":"d","schema":{},"agents":[],"enabled":true}`},
		{name: "update custom tool", method: http.MethodPut, path: "/api/tools/custom/f129-tool",
			body: `{"description":"d2","schema":{},"agents":[],"enabled":true}`},
		{name: "delete custom tool", method: http.MethodDelete, path: "/api/tools/custom/f129-tool"},
		{name: "update tool", method: http.MethodPut, path: "/api/tools/planner",
			body: `{"description":"d","schema":{},"agents":[],"enabled":true}`},
		{name: "reset tool", method: http.MethodPost, path: "/api/tools/planner/reset"},
		// intercept
		{name: "list intercept rules", method: http.MethodGet, path: "/api/intercept/rules"},
		{name: "delete intercept rule", method: http.MethodDelete, path: "/api/intercept/rules/2147483000"},
		{name: "toggle intercept rule", method: http.MethodPost, path: "/api/intercept/rules/2147483000/toggle",
			body: `{"enabled":true}`},
		{name: "intercept tool config", method: http.MethodGet, path: "/api/intercept/tool-config"},
		{name: "set intercept tool config", method: http.MethodPut, path: "/api/intercept/tool-config",
			body: `{"enabled_tools":["Bash"]}`},
		{name: "set intercept judge", method: http.MethodPut, path: "/api/intercept/judge",
			body: `{"enabled":true,"profile_id":1,"prompt":"","timeout_seconds":30,"fail_action":"deny","ask_timeout_seconds":30,"ask_timeout_action":"deny"}`},
		{name: "intercept execution", method: http.MethodGet, path: "/api/intercept/history/2147483000/execution"},
		// task assets
		{name: "attach task assets", method: http.MethodPost, path: "/api/tasks/{id}/assets",
			body: `{"asset_ids":[2147483000]}`, pathValues: map[string]string{"id": task.ID}},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := tc.path
			for k, v := range tc.pathValues {
				path = strings.ReplaceAll(path, "{"+k+"}", v)
			}
			var body *strings.Reader
			if tc.body != "" {
				body = strings.NewReader(tc.body)
			} else {
				body = strings.NewReader("")
			}
			req := httptest.NewRequest(tc.method, path, body)
			req.Header.Set("Authorization", "Bearer "+token)
			rec := httptest.NewRecorder()
			s.Handler().ServeHTTP(rec, req)

			got := rec.Body.String()
			t.Logf("%s %s → %d %s", tc.method, path, rec.Code, got)
			// 端点未注册（404 且路由未命中）不算覆盖；显式提示出来，避免假绿。
			if rec.Code == http.StatusNotFound && strings.Contains(got, "not found") {
				t.Skipf("端点可能未注册或路径不符，跳过（不计入覆盖）: %s", path)
			}
			assertNoLeak(t, got)
		})
	}
}
