package server

import (
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"
)

// F95 regression (OCR Medium `server/goals_api.go:123`):
// 人工把一条**已被 prove_goal 判定为 met** 的目标改成全新文本后，它必须回到 open。
//
// 为什么这是数据正确性而不是洁癖：`met` 是「这个目标已被证明达成」的持久结论，
// prove_goal 在旧文本上置位；planner 靠 list_goals 的 state 判断还要不要做，
// agent/tools.go 更用它做「所有目标都 met → 任务自动完成」。保留 met 等于把一条
// 刚写进去、从未验证过的新目标直接算作已完成——它要求的work 永远不会被调度。
//
// 修复前：PATCH 只改 payload，state 原样留在 met，下面的断言会读到 "met"。
func TestF95EditGoalReopensMetGoalOnTextChange(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()

	marker := fmt.Sprintf("__f95_goal_edit_%d__", time.Now().UnixNano())
	task, err := m.CreateTask("f95 goal edit", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) }()

	taskObj, ok := m.Task(task.ID)
	if !ok || taskObj == nil {
		t.Fatal("task not found after creation")
	}

	goalID, err := taskObj.Store.AddGoal(map[string]any{"text": marker + " old"}, "human")
	if err != nil {
		t.Fatal(err)
	}
	// The planner proved the ORIGINAL text.
	if err := taskObj.Store.SetNodeState(goalID, "met"); err != nil {
		t.Fatal(err)
	}

	s := &Server{ctx: context.Background(), m: m, engine: NewEngine(m), jwtKey: []byte("f95-goal-edit-key")}
	h := s.Handler()
	token, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}

	patch := func(text string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPatch,
			fmt.Sprintf("/api/tasks/%s/goals/%d", task.ID, goalID),
			strings.NewReader(fmt.Sprintf(`{"text":%q}`, text)))
		req.Header.Set("Authorization", "Bearer "+token)
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		return rec
	}

	rec := patch(marker + " completely new objective")
	if rec.Code != http.StatusOK {
		t.Fatalf("edit goal: status = %d, body = %s", rec.Code, rec.Body.String())
	}

	var got struct {
		State string `json:"state"`
		Text  string `json:"text"`
	}
	if err := json.Unmarshal(rec.Body.Bytes(), &got); err != nil {
		t.Fatalf("decode response: %v (%s)", err, rec.Body.String())
	}
	if got.State != "open" {
		t.Fatalf("state after rewriting a met goal = %q, want \"open\": the new objective was "+
			"never proven, so keeping \"met\" reports unstarted work as already done", got.State)
	}

	// The persisted row must agree with the response, not just the HTTP body.
	node, err := taskObj.Store.GetNode(goalID)
	if err != nil {
		t.Fatal(err)
	}
	if node == nil || node.State != "open" {
		t.Fatalf("persisted state = %+v, want open", node)
	}
}

// 反向契约：只改 vulnclass（文本不变）不应重置 met。
// met 是针对「这段文本」的结论，文本没变结论就仍然成立；
// 无条件重置会让每次改分类都重跑已完成的目标。
func TestF95EditGoalKeepsMetWhenTextUnchanged(t *testing.T) {
	m, err := NewManager(t.TempDir(), "")
	if err != nil {
		f169DBUnavailable(t, err)
	}
	defer m.Close()

	marker := fmt.Sprintf("__f95_goal_same_%d__", time.Now().UnixNano())
	task, err := m.CreateTask("f95 goal same", "goal", nil, 0, 0)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _, _ = m.DeleteTask(task.ID, DeleteTaskOptions{}) }()

	taskObj, ok := m.Task(task.ID)
	if !ok || taskObj == nil {
		t.Fatal("task not found after creation")
	}
	goalID, err := taskObj.Store.AddGoal(map[string]any{"text": marker}, "human")
	if err != nil {
		t.Fatal(err)
	}
	if err := taskObj.Store.SetNodeState(goalID, "met"); err != nil {
		t.Fatal(err)
	}

	s := &Server{ctx: context.Background(), m: m, engine: NewEngine(m), jwtKey: []byte("f95-goal-same-key")}
	h := s.Handler()
	token, err := signJWT(s.jwtKey)
	if err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest(http.MethodPatch,
		fmt.Sprintf("/api/tasks/%s/goals/%d", task.ID, goalID),
		strings.NewReader(fmt.Sprintf(`{"text":%q,"vulnclass":"xss"}`, marker)))
	req.Header.Set("Authorization", "Bearer "+token)
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	if rec.Code != http.StatusOK {
		t.Fatalf("edit goal (vulnclass only): status = %d, body = %s", rec.Code, rec.Body.String())
	}

	node, err := taskObj.Store.GetNode(goalID)
	if err != nil {
		t.Fatal(err)
	}
	if node == nil || node.State != "met" {
		t.Fatalf("state = %+v, want met: the text did not change, so the proof still holds", node)
	}
}
