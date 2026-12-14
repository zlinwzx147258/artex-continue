package server

import (
	"encoding/json"
	"net/http"
	"strconv"
	"strings"

	"github.com/Autumn-27/artex/db"
)

// 总览「目标管理」的人工 CRUD 接口。与 agent 侧的 set_goals 工具写同一批 goal 节点,
// 但入口是人类在 UI 上直接增删改;新增/修改后复用「复活任务」逻辑(admitTask resume:
// 终态→running、解除暂停、必要时排队),删除不复活(按产品决策)。每个变更 handler 都走
// beginTaskOperation/decInflight,避免与任务删除竞态(与意图 CRUD 一致)。

// listGoals 返回本任务的全部目标(text/vulnclass/state 拆好),供目标管理卡片渲染。
func (s *Server) listGoals(w http.ResponseWriter, r *http.Request) {
	t, ok := s.m.Task(r.PathValue("id"))
	if !ok {
		writeErr(w, 404, "task not found")
		return
	}
	goals, err := t.Store.ListByKind(db.KindGoal, 10000)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	writeJSON(w, 200, map[string]any{"goals": goalDTOs(goals)})
}

// addGoal 人工新增一个目标:落库(挂到任务根 spawns 下)→ 记一条「新增了目标」触发唤醒
// planner → 复活任务,让规划者据新目标重判是否达成。
func (s *Server) addGoal(w http.ResponseWriter, r *http.Request) {
	t, ok := s.m.Task(r.PathValue("id"))
	if !ok {
		writeErr(w, 404, "task not found")
		return
	}
	if !s.engine.beginTaskOperation(t.ID) {
		writeErr(w, 409, "任务正在删除,无法新增目标")
		return
	}
	defer s.engine.decInflight(t.ID)

	var body struct {
		Text      string `json:"text"`
		VulnClass string `json:"vulnclass"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "invalid JSON")
		return
	}
	text := strings.TrimSpace(body.Text)
	if text == "" {
		writeErr(w, 400, "目标内容不能为空")
		return
	}
	payload := map[string]any{"text": text}
	if vc := strings.TrimSpace(body.VulnClass); vc != "" {
		payload["vulnclass"] = vc
	}
	id, err := t.Store.AddGoal(payload, "human")
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	// The "spawns" edge is what makes the new goal reachable from the task root.
	// Both steps used to be discarded: a failed origin lookup (a real DB error, not
	// ErrNoRows) or a failed edge insert left the goal stored but ORPHANED — it
	// never appeared under the root in the graph, and any later pass that walks
	// descendants (lineage, compaction anchors) could not see it. Store the goal
	// only when the link that places it actually landed; otherwise the caller gets
	// an error instead of a goal it can never find in the tree.
	of, err := t.Store.OriginFactID()
	if err != nil {
		writeStoreErrMsg(w, err, "读取任务根节点失败")
		return
	}
	if of > 0 && id > 0 {
		if err := t.Store.Link(of, db.RelSpawns, id); err != nil {
			writeStoreErrMsg(w, err, "目标已写入但关联任务根节点失败")
			return
		}
	}
	t.NotifyGoal([]string{text}) // 记「人新增了目标:…」触发并唤醒 planner
	s.reviveTask(t)              // 把已完成/暂停的任务拉回运行态继续跑
	// Side effects (goal row, NotifyGoal, reviveTask) have already happened by now,
	// so a failed read-back must NOT be reported as "creation failed": the client
	// would retry and add a SECOND copy of the same goal and wake the planner
	// twice. Answer with what we know and say plainly that the read-back failed.
	node, err := t.Store.GetNode(id)
	if err != nil || node == nil {
		writeJSON(w, 200, map[string]any{
			"id":    i64s(id),
			"text":  text,
			"state": "open",
			"note":  "目标已创建，但写入后回读失败，请刷新列表确认",
		})
		return
	}
	writeJSON(w, 200, goalDTO(node))
}

// editGoal 人工修改一个目标文本(及 vulnclass):改库 → 记「用户修改了目标由 old 变为 new」
// 触发唤醒 planner → 复活任务,让规划者据新目标调整方向。
func (s *Server) editGoal(w http.ResponseWriter, r *http.Request) {
	t, ok := s.m.Task(r.PathValue("id"))
	if !ok {
		writeErr(w, 404, "task not found")
		return
	}
	if !s.engine.beginTaskOperation(t.ID) {
		writeErr(w, 409, "任务正在删除,无法修改目标")
		return
	}
	defer s.engine.decInflight(t.ID)

	gid, err := strconv.ParseInt(r.PathValue("gid"), 10, 64)
	if err != nil || gid <= 0 {
		writeErr(w, 400, "bad goal id")
		return
	}
	var body struct {
		Text      string `json:"text"`
		VulnClass string `json:"vulnclass"`
	}
	if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
		writeErr(w, 400, "invalid JSON")
		return
	}
	text := strings.TrimSpace(body.Text)
	if text == "" {
		writeErr(w, 400, "目标内容不能为空")
		return
	}
	node, err := t.Store.GetNode(gid)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if node == nil || node.Kind != db.KindGoal {
		writeErr(w, 404, "目标不存在")
		return
	}
	oldText := goalDTO(node).Text
	if err := t.Store.UpdateGoalPayload(gid, text, strings.TrimSpace(body.VulnClass)); err != nil {
		writeStoreErrMsg(w, err, "更新目标失败")
		return
	}
	// Rewriting the text of a goal that was already proven makes the stored state
	// a claim about text that no longer exists: `prove_goal` had marked it "met"
	// because the OLD wording was demonstrated, and the planner (plus the
	// all-goals-met auto-completion in agent/tools.go) reads that flag as "this
	// goal is done". Keeping it meant a brand-new objective counted as achieved
	// the moment it was typed, so the work it asked for could never be scheduled.
	// Only a genuine text change reopens it — editing just the vulnclass is not a
	// new objective, and neither is re-saving identical text.
	if oldText != text && node.State == "met" {
		if err := t.Store.SetNodeState(gid, "open"); err != nil {
			writeStoreErr(w, err)
			return
		}
	}
	t.NotifyGoalEdited(oldText, text) // 记「人修改了目标由 old 变为 new」触发并唤醒 planner
	s.reviveTask(t)                   // 与新增一致:复活任务据新目标重判
	// Same hazard as createGoal: the update and its notifications are already
	// committed, so reporting 500 here made the client retry an edit that had
	// succeeded (re-notifying the planner each time).
	updated, err := t.Store.GetNode(gid)
	if err != nil || updated == nil {
		writeJSON(w, 200, map[string]any{
			"id":    i64s(gid),
			"text":  text,
			"state": "open",
			"note":  "目标已更新，但写入后回读失败，请刷新列表确认",
		})
		return
	}
	writeJSON(w, 200, goalDTO(updated))
}

// deleteGoal 人工删除一个目标(硬删除,级联删边/锚点):删库 → 记「用户删除了该目标 X」
// 触发唤醒 planner 据此重判剩余目标。按产品决策,删除【不】复活任务。
func (s *Server) deleteGoal(w http.ResponseWriter, r *http.Request) {
	t, ok := s.m.Task(r.PathValue("id"))
	if !ok {
		writeErr(w, 404, "task not found")
		return
	}
	if !s.engine.beginTaskOperation(t.ID) {
		writeErr(w, 409, "任务正在删除,无法删除目标")
		return
	}
	defer s.engine.decInflight(t.ID)

	gid, err := strconv.ParseInt(r.PathValue("gid"), 10, 64)
	if err != nil || gid <= 0 {
		writeErr(w, 400, "bad goal id")
		return
	}
	node, err := t.Store.GetNode(gid)
	if err != nil {
		writeStoreErr(w, err)
		return
	}
	if node == nil || node.Kind != db.KindGoal {
		writeErr(w, 404, "目标不存在")
		return
	}
	text := goalDTO(node).Text
	if err := t.Store.DeleteGoal(gid); err != nil {
		writeStoreErrMsg(w, err, "删除目标失败")
		return
	}
	t.NotifyGoalDeleted(text) // 记「人删除了该目标:…」触发并唤醒 planner(不复活任务)
	writeJSON(w, 200, map[string]bool{"ok": true})
}
