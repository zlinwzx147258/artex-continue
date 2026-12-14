package server

import (
	"bytes"
	"errors"
	"fmt"
	"log"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/Autumn-27/artex/db"
)

// F133: POST /api/tasks 的兜底错误分支（原 server.go:1634 `writeErr(w, 500, err.Error())`）
// 会把整个建任务事务的错误原文回显给客户端。该事务含 10+ 条 INSERT，err 基本都来自
// pgx 驱动，因此这是一条真实的驱动原文泄露路径——F129 只报告未修（判为「不确定」）。
//
// 本文件锁定两条不变量：
//  1. 真实驱动错误 → 500 + 泛化文案，响应体不含驱动/SQL 细节；细节移到服务端日志。
//  2. 用户可见的输入错误仍然是 400 + 中文可读文案（handler 预先校验，契约不变）。
//
// leakMarkers / setupF121 / assertNoLeak 复用 f121_store_err_e2e_test.go（同 package）。

// f133PostCreateTask 发一个建任务请求并返回状态码与响应体。
func f133PostCreateTask(t *testing.T, s *Server, token, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/tasks", strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	s.Handler().ServeHTTP(rec, req)
	return rec.Code, rec.Body.String()
}

// 真实存储故障（连接池已关闭）→ 不得回显 `sql: database is closed` 之类的驱动原文，
// 且该原文必须仍可在服务端日志里找到（细节是「搬走」而不是「丢掉」）。
func TestF133CreateTaskDoesNotEchoStoreDriverError(t *testing.T) {
	s, token, cleanup := setupF121(t, "f133 create task driver error")
	defer cleanup()

	if err := s.m.pg.Close(); err != nil {
		t.Fatal(err)
	}

	// 捕获日志：断言隐藏的细节确实被搬到了日志，而不是被丢弃。
	var logs bytes.Buffer
	prev := log.Writer()
	log.SetOutput(&logs)
	defer log.SetOutput(prev)

	// 描述里不能出现 URL，否则会先被资产闸门拦下（那是另一条分支）。
	code, got := f133PostCreateTask(t, s, token,
		`{"description":"f133 create task driver error","goal":"goal"}`)

	t.Logf("POST /api/tasks（池已关闭）→ %d %s", code, got)
	if code != http.StatusInternalServerError {
		t.Fatalf("池关闭后建任务应 500，得到 %d: %s", code, got)
	}
	assertNoLeak(t, got)
	if !strings.Contains(got, taskCreateErrText) {
		t.Fatalf("响应应为泛化文案 %q，得到 %s", taskCreateErrText, got)
	}
	if !strings.Contains(logs.String(), "database is closed") {
		t.Fatalf("被隐藏的驱动原文未出现在服务端日志中（细节应被搬走而非丢弃）: %q", logs.String())
	}
}

// 回归：真正的用户输入非法必须仍是 400 + 可读中文，不能被新的泛化分支吞掉
// （否则就是把用户错误伪装成服务端故障，与 F133 修正的方向相反）。
func TestF133CreateTaskUserInputStaysBadRequest(t *testing.T) {
	s, token, cleanup := setupF121(t, "f133 create task input")
	defer cleanup()

	// 重复检测排在存在性检测之后，所以需要一个**真实存在**的任务 id 才能走到它。
	source, err := s.m.CreateTaskWithOptions("f133 dup source base", "goal", db.TaskCreateOptions{})
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _, _ = s.m.DeleteTask(source.ID, DeleteTaskOptions{DeleteAssets: true}) })

	overLimit := make([]string, 0, db.MaxTaskSourceCount+1)
	for i := 0; i < db.MaxTaskSourceCount+1; i++ {
		overLimit = append(overLimit, fmt.Sprintf("%q", fmt.Sprint(i+1)))
	}

	for _, tc := range []struct {
		name string
		body string
		want string
	}{
		{
			name: "来源任务超上限",
			body: `{"description":"f133 over limit","goal":"goal","source_task_ids":[` + strings.Join(overLimit, ",") + `]}`,
			want: fmt.Sprintf("关联任务最多选择 %d 个", db.MaxTaskSourceCount),
		},
		{
			name: "来源任务不存在",
			body: `{"description":"f133 missing source","goal":"goal","source_task_ids":["2147483000"]}`,
			want: "关联任务 #2147483000 不存在",
		},
		{
			name: "来源任务 id 非法",
			body: `{"description":"f133 zero source","goal":"goal","source_task_ids":["0"]}`,
			want: "关联任务 id 无效或重复",
		},
		{
			name: "来源任务 id 重复",
			body: `{"description":"f133 dup source","goal":"goal","source_task_ids":["` + source.ID + `","` + source.ID + `"]}`,
			want: "关联任务 id 无效或重复",
		},
		{
			name: "LLM 配置 id 非法",
			body: `{"description":"f133 bad profile","goal":"goal","llm_profile_ids":[0]}`,
			want: "LLM 配置 id 无效或重复",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			code, got := f133PostCreateTask(t, s, token, tc.body)
			t.Logf("%s → %d %s", tc.name, code, got)
			if code != http.StatusBadRequest {
				t.Fatalf("用户输入错误应返回 400，得到 %d: %s", code, got)
			}
			if !strings.Contains(got, tc.want) {
				t.Fatalf("响应应含可读文案 %q，得到 %s", tc.want, got)
			}
			if strings.Contains(got, taskCreateErrText) {
				t.Fatalf("用户输入错误不应被泛化成服务端故障: %s", got)
			}
		})
	}
}

// writeStoreErrMsg 的分层契约（无需数据库，锁定 createTask 兜底分支所用的路径）：
//   - db sentinel（含 %w 包装）→ 逐字节等同旧的 writeErr(w, 500, err.Error())；
//   - 其它 → 500 + handler 文案，不回显原文。
func TestF133TaskStoreErrSplitsSentinelsFromUnknown(t *testing.T) {
	wrapped := []error{
		fmt.Errorf("%w: category id must be positive", db.ErrTaskCategoryInvalid),
		db.ErrTaskCategoryNotFound,
		fmt.Errorf("%w: got more than %d unique companies", db.ErrTaskCompanyIDsInvalid, db.MaxTaskCompanyCount),
		db.ErrTaskCompanyNotFound,
	}
	for _, err := range wrapped {
		rec := httptest.NewRecorder()
		writeStoreErrMsg(rec, err, taskCreateErrText)
		if rec.Code != http.StatusInternalServerError {
			t.Errorf("%v: 状态码=%d, 期望 500", err, rec.Code)
		}
		legacy := httptest.NewRecorder()
		writeErr(legacy, http.StatusInternalServerError, err.Error())
		if rec.Body.String() != legacy.Body.String() {
			t.Errorf("sentinel 措辞不再是契约（应逐字节保持）:\n got=%s\nwant=%s",
				rec.Body.String(), legacy.Body.String())
		}
	}

	// 非 sentinel：泛化，且不含原文（这里用驱动错误的典型原文验证）。
	raw := errors.New("sql: database is closed")
	rec := httptest.NewRecorder()
	writeStoreErrMsg(rec, raw, taskCreateErrText)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("状态码=%d, 期望 500", rec.Code)
	}
	if body := rec.Body.String(); !strings.Contains(body, taskCreateErrText) || strings.Contains(body, raw.Error()) {
		t.Fatalf("未知错误应泛化，得到 %s", body)
	}

	// nil：保持既有 `if err != nil` 调用形状下的 no-op 语义。
	rec = httptest.NewRecorder()
	writeStoreErrMsg(rec, nil, taskCreateErrText)
	if rec.Body.Len() != 0 || rec.Code != http.StatusOK {
		t.Fatalf("err=nil 应为 no-op，得到 %d %s", rec.Code, rec.Body.String())
	}
}
