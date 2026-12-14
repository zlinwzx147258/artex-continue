package server

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"
)

// =====================================================================
// R101 · 错误分类与恢复的契约钉住用例
//
// 本轮把一批 `writeErr(w, 500, err.Error())` 改成 writeStoreErrMsg（泛化文案 +
// 服务端日志），并把「删除屏障挡住」从 500 改成 409。这类改动最怕「只加日志」式
// 假修复（F88 的教训）：只看日志变多不算修复。下面的断言针对**可观察的响应**
// （状态码 + 无内部细节），与日志无关。
// =====================================================================

// 技能列表在目录不可读时是真实服务端故障：必须 500，且不得回显底层 os 错误里的
// 绝对路径（此前是 err.Error() 原样回显，属 F121 同类泄露）。
//
// 夹具：把 skillDir 指向一个**文件**。handler 开头 `_ = os.MkdirAll(skillDir)` 会
// 静默失败（它忽略返回值），随后 os.ReadDir 必然报错——这正是要覆盖的分支。
// 该分支在 return 之前不会触碰 s.m，因此不需要 Manager。
func TestR101SkillListHidesFilesystemError(t *testing.T) {
	marker := "r101-missing-dir"
	dir := t.TempDir()
	asFile := dir + "/" + marker
	if err := os.WriteFile(asFile, []byte("not a directory"), 0o644); err != nil {
		t.Fatal(err)
	}
	s := &Server{skillDir: asFile}
	rec := httptest.NewRecorder()
	s.fsListSkills(rec, httptest.NewRequest(http.MethodGet, "/api/skills", nil))

	body := rec.Body.String()
	t.Logf("fsListSkills → %d %s", rec.Code, body)
	if rec.Code != http.StatusInternalServerError {
		t.Fatalf("期望 500，得到 %d: %s", rec.Code, body)
	}
	if strings.Contains(body, marker) {
		t.Fatalf("响应体回显了服务端路径: %s", body)
	}
	var out map[string]any
	if err := json.Unmarshal(rec.Body.Bytes(), &out); err != nil {
		t.Fatalf("响应不是 JSON: %v (%s)", err, body)
	}
	if msg, _ := out["error"].(string); msg == "" {
		t.Fatalf("缺少 error 文案: %s", body)
	}
}

// errTaskBeingDeleted 是「删除屏障挡住」的哨兵：必须可被 errors.Is 命中，
// 且被包装（回滚失败信息）后仍然命中，否则 rerunIntent/rerunBlocked/deepenFinding
// 的 409 映射会静默退化回 500 并回显驱动原文。
func TestR101TaskBeingDeletedSentinelIsMatchableWhenWrapped(t *testing.T) {
	if got, want := errTaskBeingDeleted.Error(), "task is being deleted"; got != want {
		t.Fatalf("文案漂移（多处契约依赖逐字一致）: %q != %q", got, want)
	}
	plain := errTaskBeingDeleted
	if !errors.Is(plain, errTaskBeingDeleted) {
		t.Fatal("裸哨兵应被 errors.Is 命中")
	}
	wrapped := fmt.Errorf("%w; restore intent 7 after admission failure: %v",
		errTaskBeingDeleted, errors.New("some rollback detail"))
	if !errors.Is(wrapped, errTaskBeingDeleted) {
		t.Fatal("包装后的哨兵未被 errors.Is 命中 → 409 映射会退化为 500")
	}
	// 反面：驱动错误绝不能被误判成冲突，否则真实故障会被降级成 409。
	if errors.Is(errors.New("sql: database is closed"), errTaskBeingDeleted) {
		t.Fatal("驱动错误被误判为删除屏障")
	}
}

// 删除屏障下重跑 → 409（冲突），不能是 500。handler 前段与 admitTask 两处都可能
// 拦下，两条路径都必须是 409。
func TestR101RerunBlockedWhileDeletingIsConflict(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()

	task, err := m.CreateTask("r101 rerun barrier", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = m.pg.Exec(`UPDATE tasks SET deleted_at=NULL WHERE id=$1`, task.ID)
		_, _ = m.DeleteTask(task.ID, DeleteTaskOptions{})
	}()

	s := newAdmissionTestServer(m, nil)
	// BeginDelete 装上删除屏障（生产路径：beginTaskDelete → BeginDelete），
	// 屏障保持到 AbortDelete/StopTask；于是 beginTaskOperation 必定失败。
	// 注意不能用 StopTask：它会顺手把 deleting 清掉。
	if !s.engine.BeginDelete(task.ID) {
		t.Fatal("BeginDelete 未装上删除屏障")
	}

	req := httptest.NewRequest(http.MethodPost, "/api/tasks/1/intents/rerun-blocked", nil)
	req.SetPathValue("id", task.ID)
	rec := httptest.NewRecorder()
	s.rerunBlocked(rec, req)

	body := rec.Body.String()
	t.Logf("rerun-blocked while deleting → %d %s", rec.Code, body)
	if rec.Code != http.StatusConflict {
		t.Fatalf("删除屏障下重跑应为 409，得到 %d: %s", rec.Code, body)
	}
}

// 上面那条用例实际由 handler 前段的 beginTaskOperation 拦下，走不到 admitTask。
// 这条直接钉住本轮改动的分支：删除屏障下 admitTask 必须返回 errTaskBeingDeleted
// （而不是裸 fmt.Errorf），否则调用方的 errors.Is 判定失效、又退回 500 回显驱动原文。
func TestR101AdmitReturnsDeletionSentinel(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()

	task, err := m.CreateTask("r101 admit sentinel", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		_, _ = m.pg.Exec(`UPDATE tasks SET deleted_at=NULL WHERE id=$1`, task.ID)
		_, _ = m.DeleteTask(task.ID, DeleteTaskOptions{})
	}()

	s := newAdmissionTestServer(m, nil)
	if !s.engine.BeginDelete(task.ID) {
		t.Fatal("BeginDelete 未装上删除屏障")
	}
	// 取出引擎持有的同一指针（admitTaskWhen 用 current != t 判 stale handle）。
	live, ok := s.m.Task(task.ID)
	if !ok {
		t.Fatal("task 不在 manager 里")
	}
	if _, err := s.admitTask(live, "resume"); !errors.Is(err, errTaskBeingDeleted) {
		t.Fatalf("admitTask err=%v，期望 errors.Is(err, errTaskBeingDeleted)=true", err)
	}
	// 顺带断言：该分支下 admitTask 不应返回任何驱动错误（回归 F121 类泄露）。
	if _, err := s.admitTask(live, "resume"); err != nil {
		if strings.Contains(err.Error(), "sql:") || strings.Contains(err.Error(), "pgx") {
			t.Fatalf("admitTask 透出了驱动原文: %v", err)
		}
	}
}
