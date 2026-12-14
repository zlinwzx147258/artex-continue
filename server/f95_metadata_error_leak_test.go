package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

// F95 regression（OCR Medium `server/task_metadata.go:56-60`，security）：
// 元数据更新失败时，**数据库原始错误**不得回显给客户端。
//
// pgx 的错误文本会带出语句片段、列名，常常还带行值（例如
// `ERROR: duplicate key value violates unique constraint "tasks_name_key"`
// 或扫描失败时的 column/type 名）。旧实现是 `writeErr(w, 500, err.Error())`，
// 任何能 PATCH 任务的人都能把库结构与数据当错误信息读出来。
//
// 修复后：错误进服务端日志，客户端只拿到一句泛化文案。断言的是**响应体**，
// 所以「只加一行 log 而不改返回」会让本用例失败——这正是判据。
func TestF95TaskMetadataDoesNotEchoDatabaseError(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()

	task, err := m.CreateTask("f95 metadata error leak", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) }()

	s := &Server{m: m, engine: NewEngine(m), jwtKey: []byte("f95-metadata-key")}
	token, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}

	// 关掉底层连接池，让 UpdateTaskMetadata 必然失败并产生一个真实的驱动错误
	// （而不是构造出来的假错误）。
	if err := m.pg.Close(); err != nil {
		t.Fatal(err)
	}

	body, _ := json.Marshal(map[string]any{"name": "renamed after close"})
	req := httptest.NewRequest(http.MethodPatch, "/api/tasks/"+task.ID, bytes.NewReader(body))
	req.SetPathValue("id", task.ID)
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.updateTaskMetadata(rec, req)

	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("关闭连接池后应回 500，得到 %d: %s", rec.Code, rec.Body.String())
	}
	got := rec.Body.String()

	// 这些是驱动/SQL 错误的典型特征串，任何一个出现都说明原始错误被回显了。
	for _, leak := range []string{
		"sql:", "SQLSTATE", "pq:", "pgx", "closed pool", "database/sql",
		"tasks", "UPDATE", "SELECT", "constraint",
	} {
		if strings.Contains(got, leak) {
			t.Fatalf("响应体泄露了数据库/驱动细节（含 %q）: %s", leak, got)
		}
	}
	// 必须给出一句可读的泛化文案，而不是空体或英文驱动文本。
	if !strings.Contains(got, "失败") {
		t.Fatalf("应返回可读的泛化错误文案，得到: %s", got)
	}
}
