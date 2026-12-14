package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/agent"
)

// =====================================================================
// R78 · 追查 R73 未列的三处 500 回显（rerunIntent / rerunBlocked / deepenFinding）
//
// 这三处的形态都是 `writeErr(w, 500, err.Error())`，而 err 来自
// admitTask → admitTaskWhen → m.ApplyTaskAdmission，后者在 QueryRow 失败时
// `return err` 原样透出 pgx 驱动错误（server/manager.go:1237 附近）。
//
// 关键问题不是形态而是**可达性**：池关闭时更早的 s.m.Task(id) 取不到任务会先 404，
// 于是这条分支可能根本走不到。本用例就测这一点，并诚实记录结论。
// =====================================================================

func r78head(s string, n int) string {
	if len(s) > n {
		return s[:n]
	}
	return s
}

func TestR78RerunIntentReachability(t *testing.T) {
	s, token, cleanup := setupF121(t, "r78 rerun")
	defer cleanup()
	// 夹具注意：setupF121 手工拼 Server 时没设 ctx，而生产 New() 一定会设
	// （server.New 第一行就 loadOrCreateJWTKey，ctx 由 main 传入）。建任务会触发
	// startTaskEngine→execContextFor(ctx)，nil ctx 会 panic —— 那是夹具缺口，
	// 不是产品缺陷，所以这里补上，避免把夹具问题误报成缺陷。
	s.ctx = context.Background()
	// 同理，夹具的 map 字段也没初始化，而建任务会让后台 goroutine 走到
	// agentsForTask，向这些 map 里写（assignment to entry in nil map）。
	// 生产 New() 会把它们全部建好；这里补齐，避免夹具缺口掩盖真实结论。
	s.chatBusy = map[string]bool{}
	s.chatCancel = map[string]context.CancelCauseFunc{}
	s.triggerQ = map[string][]triggeredRun{}
	s.triggerActive = map[string]int{}
	s.profChatAgents = map[int64]*agent.ChatAgent{}
	s.taskAgents = map[string]*taskAgentBundle{}

	// 先建一个任务（池还活着）。
	body := `{"description":"r78 rerun probe","goal":"goal"}`
	req := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	t.Logf("建任务: %d %s", rec.Code, r78head(rec.Body.String(), 200))
	if rec.Code != 200 && rec.Code != 201 {
		t.Skipf("建任务未成功（code=%d），无法继续", rec.Code)
	}
	var created map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &created); err != nil {
		t.Skipf("响应不是 JSON: %v", err)
	}
	var id string
	for _, k := range []string{"id", "task_id", "taskId"} {
		if v, ok := created[k]; ok {
			id = fmt.Sprint(v)
			break
		}
	}
	if id == "" || id == "<nil>" {
		t.Skipf("响应里找不到任务 id: %s", r78head(rec.Body.String(), 200))
	}
	t.Logf("任务 id=%s", id)

	// 关池 → 制造真实驱动错误。
	if err := s.m.pg.Close(); err != nil {
		t.Fatal(err)
	}

	for _, tc := range []struct{ name, path string }{
		{"rerunIntent", "/api/tasks/" + id + "/intents/1/rerun"},
		{"rerunBlocked", "/api/tasks/" + id + "/intents/rerun-blocked"},
		{"deepenFinding", "/api/exploration/findings/1/deepen"},
	} {
		req := httptest.NewRequest(http.MethodPost, tc.path, strings.NewReader("{}"))
		req.Header.Set("Authorization", "Bearer "+token)
		req.Header.Set("Content-Type", "application/json")
		rec := httptest.NewRecorder()
		s.Handler().ServeHTTP(rec, req)
		got := rec.Body.String()
		t.Logf("%-14s → %d %s", tc.name, rec.Code, r78head(got, 220))

		if rec.Code != http.StatusInternalServerError {
			t.Logf("  （未走到 500 回显分支，code=%d → 该路径在实际拓扑下不可达）", rec.Code)
			continue
		}
		leaked := false
		for _, leak := range leakMarkers {
			if strings.Contains(got, leak) {
				t.Errorf("❌ %s 在 500 响应里回显了驱动细节 %q: %s", tc.name, leak, got)
				leaked = true
				break
			}
		}
		if !leaked {
			t.Logf("  ✓ %s 的 500 响应未含驱动特征串", tc.name)
		}
	}
}
